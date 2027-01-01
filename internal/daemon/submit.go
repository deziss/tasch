package daemon

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strconv"
	"strings"
	"time"

	pb "github.com/deziss/tasch/api/v1"
	"github.com/deziss/tasch/internal/auth"
	"github.com/deziss/tasch/internal/logging"
	"github.com/deziss/tasch/internal/policy"
	"github.com/deziss/tasch/pkg/matchmaker"
	"github.com/deziss/tasch/pkg/scheduler"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// jobIDBytes is the entropy in a job ID, in bytes.
//
// IDs were an 8-character UUID prefix — 32 bits, which by the birthday bound collides with
// ~50% probability at only ~77k jobs, and nothing ever evicts a job from memory or from the
// database. 64 bits pushes that to billions of jobs while keeping the ID short enough to
// retype from a terminal. Enqueue rejects a duplicate outright, so a collision fails loudly
// instead of overwriting another job.
const jobIDBytes = 8

// newJobID returns a random 16-character hex job identifier.
func newJobID() string {
	b := make([]byte, jobIDBytes)
	if _, err := rand.Read(b); err != nil {
		// crypto/rand failing is not recoverable here, and a predictable ID would be worse
		// than none: fall back to a UUID, which is still unique.
		return strings.ReplaceAll(uuid.New().String(), "-", "")[:jobIDBytes*2]
	}
	return hex.EncodeToString(b)
}

// Compiled once rather than on every submit.
var (
	celCPURegex = regexp.MustCompile(`cpu_cores\s*(?:>=|==|>)\s*(\d+)`)
	celMemRegex = regexp.MustCompile(`total_memory_mb\s*(?:>=|==|>)\s*(\d+)`)
)

// maxGroupNodes caps a distributed job's rank count. num_nodes was only clamped upward, so a
// single request could create an unbounded number of jobs and log entries.
const maxGroupNodes = 1024

// principalUser returns the accounting identity for a request: the authenticated principal when
// auth is on, otherwise the client-supplied name.
func principalUser(ctx context.Context, requested string) string {
	if p := auth.FromContext(ctx); p != auth.Anonymous {
		return p.Name
	}
	if requested == "" {
		return "anonymous"
	}
	return requested
}

// resourceRequest determines what a job reserves.
//
// Explicit values win. When a client sends none, the reservation falls back to scraping the
// CEL requirement, which is how it always worked and is kept for older clients — but that
// scrape only recognises a literal `cpu_cores >= N` shape, so `8 <= ad.cpu_cores`,
// `ad.cpu_cores in [8,16]`, or any disjunction reserved nothing at all and let jobs pack onto
// a node without limit. Prefer the explicit fields.
func resourceRequest(celRequirement string, explicitCPUs, explicitMemMB int) (cpus, memMB int) {
	inferredCPUs, inferredMem := parseCELRequirement(celRequirement)
	cpus, memMB = explicitCPUs, explicitMemMB
	if cpus <= 0 {
		cpus = inferredCPUs
	}
	if memMB <= 0 {
		memMB = inferredMem
	}
	return cpus, memMB
}

// checkSatisfiable rejects a requirement that provably cannot be met by this cluster.
//
// The distinction that matters is between "no node has this *value*" and "no node has reported this
// *attribute yet*". A worker running an older build advertises fewer fields, and a cluster where the
// only Windows box is briefly rebooting must not have Windows jobs rejected outright - so a
// requirement constraining an attribute nothing advertises is accepted, while one constraining a
// known attribute with an impossible value is refused with the values that do exist.
func (s *schedulerServer) checkSatisfiable(requirement string) error {
	ads := s.workerAdvertisements()
	if len(ads) == 0 {
		// Nothing to check against: no workers have joined yet.
		return nil
	}

	if !someNodeReportsAll(ads, matchmaker.ReferencedAttributes(requirement)) {
		// Some referenced attribute has not been reported by any single node yet (an old worker
		// build, or the only node of that kind is rebooting). Refusing here would reject a valid
		// submission for a reason the operator cannot see.
		return nil
	}

	if err := s.eval.Satisfiable(requirement, ads); err != nil {
		var unsat *matchmaker.UnsatisfiableError
		if errors.As(err, &unsat) {
			return status.Error(codes.FailedPrecondition, unsat.Error())
		}
		return status.Errorf(codes.InvalidArgument, "invalid cel_requirement: %v", err)
	}
	return nil
}

// workerAdvertisements returns the ClassAd JSON of every node currently gossiping, including cordoned
// ones: a cordoned node still tells us what this cluster is made of, and a job that would match it
// once it is uncordoned is not unsatisfiable.
func (s *schedulerServer) workerAdvertisements() []string {
	if s.disc == nil {
		return nil
	}
	members := s.disc.Members()
	ads := make([]string, 0, len(members))
	for _, m := range members {
		if len(m.Meta) > 0 {
			ads = append(ads, string(m.Meta))
		}
	}
	return ads
}

// someNodeReportsAll reports whether at least one advertisement carries every attribute, meaning the
// fleet is reporting the fields the requirement constrains and it is safe to judge it.
func someNodeReportsAll(ads []string, attrs []string) bool {
	if len(attrs) == 0 {
		return true
	}
	for _, ad := range ads {
		var m map[string]interface{}
		if err := json.Unmarshal([]byte(ad), &m); err != nil {
			continue
		}
		complete := true
		for _, attr := range attrs {
			if _, ok := m[attr]; !ok {
				complete = false
				break
			}
		}
		if complete {
			return true
		}
	}
	return false
}

func (s *schedulerServer) SubmitJob(ctx context.Context, req *pb.SubmitJobRequest) (*pb.SubmitJobResponse, error) {
	resp, err := s.submitJob(ctx, req)
	if err != nil {
		return nil, err
	}
	what := "job " + resp.JobId
	if resp.ArrayId != "" {
		what = fmt.Sprintf("array %s, first job %s", resp.ArrayId, resp.JobId)
	}
	if err := s.confirmSaved(ctx, what); err != nil {
		return nil, err
	}
	return resp, nil
}

// submitJob queues the work. The caller waits for the disk, after the quota lock is released:
// otherwise every submission would need a disk write of its own.
func (s *schedulerServer) submitJob(ctx context.Context, req *pb.SubmitJobRequest) (*pb.SubmitJobResponse, error) {
	var array *arraySpec
	jobs := 1
	if req.Array != "" {
		var err error
		if array, err = parseArraySpec(req.Array); err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "invalid array: %v", err)
		}
		jobs = len(array.Indices)
	}
	defer s.lockQuota()()
	adm, err := s.admit(ctx, submission{
		requirement: req.CelRequirement, user: req.User,
		account: req.Account, partition: req.Partition,
		priority: req.Priority, walltime: req.WalltimeSeconds,
		gpus: req.GpusRequired, cpus: req.CpusRequired, memoryMB: req.MemoryRequiredMb,
		jobs: jobs,
	})
	if err != nil {
		return nil, err
	}

	// Every dependency must already exist. Catching a typo here rather than leaving the job
	// queued forever is the immediate benefit; the structural one is that a job can only ever
	// depend on something submitted before it, so a cycle cannot be expressed and nothing has to
	// go looking for one.
	for _, depID := range req.DependsOn {
		if !s.queue.KnownJob(depID) {
			return nil, status.Errorf(codes.InvalidArgument,
				"depends_on names job %s, which does not exist; a dependency must be submitted first", depID)
		}
	}
	mode, err := normalizeDependencyMode(req.DependencyMode)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	newJob := func(id string) *scheduler.Job {
		return &scheduler.Job{
			ID: id, Requirement: req.CelRequirement, Command: req.Command,
			SubmitTime: time.Now(), Priority: adm.effectivePriority, User: adm.user,
			WalltimeSeconds: adm.walltime, GPUsRequired: int(req.GpusRequired),
			CPUsRequired: adm.cpus, MemoryRequiredMB: adm.memoryMB, BasePriority: adm.basePriority,
			EnvVars: req.EnvVars, MaxRetries: s.cfg.MaxRetries,
			DependsOn: req.DependsOn, DependencyMode: mode,
			Partition: adm.partition, Account: adm.account,
		}
	}

	if array != nil {
		return s.submitArray(req, array, newJob, adm)
	}

	jobID := newJobID()
	if err := s.state.Enqueue(newJob(jobID)); err != nil {
		return nil, s.enqueueError("job", err)
	}

	jobsSubmittedTotal.WithLabelValues(adm.user).Inc()
	s.appendLog(jobID, "INFO", fmt.Sprintf("Job queued | Priority: %d | GPUs: %d | Retries: %d | Expr: '%s'", adm.effectivePriority, req.GpusRequired, s.cfg.MaxRetries, req.CelRequirement))
	if len(req.DependsOn) > 0 {
		s.appendLog(jobID, "INFO", fmt.Sprintf("Waiting on %s (%s)", strings.Join(req.DependsOn, ", "), mode))
	}
	logging.Job(jobID).Info("queued", "user", adm.user, "priority", adm.effectivePriority, "gpus", req.GpusRequired)
	return &pb.SubmitJobResponse{JobId: jobID, Status: "QUEUED", JobIds: []string{jobID}}, nil
}

// policyError maps a policy refusal onto the right gRPC code: naming something that does not
// exist is a malformed request, while naming something you may not use is not.
func policyError(err error) error {
	var access policy.AccessDenied
	if errors.As(err, &access) {
		return status.Error(codes.PermissionDenied, err.Error())
	}
	return status.Error(codes.InvalidArgument, err.Error())
}

// normalizeDependencyMode validates the requested mode and supplies the default.
func normalizeDependencyMode(mode string) (string, error) {
	switch mode {
	case "":
		return scheduler.DependAfterOK, nil
	case scheduler.DependAfterOK, scheduler.DependAfterAny, scheduler.DependAfterNotOK:
		return mode, nil
	default:
		return "", fmt.Errorf("dependency_mode must be %q, %q or %q (got %q)",
			scheduler.DependAfterOK, scheduler.DependAfterAny, scheduler.DependAfterNotOK, mode)
	}
}

// submitArray expands an array specification into one job per index and enqueues them together.
//
// The enqueue is one operation on purpose. Half an array is worse than none: the user cannot
// ask for "the rest" without first working out which rest, while the tasks that did land are
// already occupying the cluster.
func (s *schedulerServer) submitArray(req *pb.SubmitJobRequest, spec *arraySpec,
	newJob func(string) *scheduler.Job, adm *admitted) (*pb.SubmitJobResponse, error) {

	arrayID := newJobID()
	jobs := make([]*scheduler.Job, 0, len(spec.Indices))
	ids := make([]string, 0, len(spec.Indices))
	for _, index := range spec.Indices {
		job := newJob(newJobID())
		job.ArrayID = arrayID
		job.ArrayIndex = index
		job.ArrayMaxConcurrent = spec.MaxConcurrent
		job.ArraySpec = req.Array
		// Each task needs its own environment map: they share a template, but the index is what
		// distinguishes them, and a shared map would give every task the last one written.
		job.EnvVars = arrayTaskEnv(req.EnvVars, arrayID, index, len(spec.Indices))
		jobs = append(jobs, job)
		ids = append(ids, job.ID)
	}

	done := s.persist.Together()
	err := s.state.EnqueueBatch(jobs)
	done()
	if err != nil {
		return nil, s.enqueueError("array", err)
	}

	jobsSubmittedTotal.WithLabelValues(adm.user).Add(float64(len(jobs)))
	for _, job := range jobs {
		s.appendLog(job.ID, "INFO", fmt.Sprintf("Array %s task %d queued | Priority: %d",
			arrayID, job.ArrayIndex, adm.effectivePriority))
	}
	slog.Info("array queued", "array_id", arrayID, "tasks", len(jobs),
		"max_concurrent", spec.MaxConcurrent, "user", adm.user)

	return &pb.SubmitJobResponse{
		JobId: ids[0], Status: "QUEUED", JobIds: ids, ArrayId: arrayID,
	}, nil
}

// arrayTaskEnv builds one task's environment: the submitter's variables plus the index, which
// is the only thing that distinguishes the tasks from one another.
func arrayTaskEnv(base map[string]string, arrayID string, index, count int) map[string]string {
	env := make(map[string]string, len(base)+3)
	for k, v := range base {
		env[k] = v
	}
	env["TASCH_ARRAY_ID"] = arrayID
	env["TASCH_ARRAY_TASK_ID"] = strconv.Itoa(index)
	env["TASCH_ARRAY_TASK_COUNT"] = strconv.Itoa(count)
	return env
}

func (s *schedulerServer) SubmitDistributedJob(ctx context.Context, req *pb.SubmitDistributedJobRequest) (*pb.SubmitDistributedJobResponse, error) {
	resp, err := s.submitDistributedJob(ctx, req)
	if err != nil {
		return nil, err
	}
	if err := s.confirmSaved(ctx, fmt.Sprintf("group %s, first job %s", resp.GroupId, resp.JobIds[0])); err != nil {
		return nil, err
	}
	return resp, nil
}

func (s *schedulerServer) submitDistributedJob(ctx context.Context, req *pb.SubmitDistributedJobRequest) (*pb.SubmitDistributedJobResponse, error) {
	// A group of zero ranks registers a gang that can never be satisfied and never fails: it
	// occupies a slot in the pending-group list for the whole gang timeout and reports nothing.
	if req.NumNodes < 1 || req.NumNodes > maxGroupNodes {
		return nil, status.Errorf(codes.InvalidArgument,
			"num_nodes must be between 1 and %d (got %d)", maxGroupNodes, req.NumNodes)
	}
	if req.MasterPort < 0 || req.MasterPort > 65535 {
		return nil, status.Errorf(codes.InvalidArgument,
			"master_port must be between 0 and 65535 (got %d)", req.MasterPort)
	}
	masterPort := int(req.MasterPort)
	if masterPort == 0 {
		masterPort = 29500
	}
	numNodes, gpusPerNode := int(req.NumNodes), int(req.GpusPerNode)

	defer s.lockQuota()()
	adm, err := s.admit(ctx, submission{
		requirement: req.CelRequirement, user: req.User,
		account: req.Account, partition: req.Partition,
		priority: req.Priority, walltime: req.WalltimeSeconds,
		gpus: req.GpusPerNode, jobs: numNodes,
	})
	if err != nil {
		return nil, err
	}

	groupID := "dj-" + newJobID()
	now := time.Now()
	jobs := make([]*scheduler.Job, 0, numNodes)
	jobIDs := make([]string, 0, numNodes)
	for rank := 0; rank < numNodes; rank++ {
		envVars := make(map[string]string, len(req.EnvVars)+5)
		for k, v := range req.EnvVars {
			envVars[k] = v
		}
		envVars["RANK"] = strconv.Itoa(rank)
		envVars["WORLD_SIZE"] = strconv.Itoa(numNodes)
		envVars["MASTER_PORT"] = strconv.Itoa(masterPort)
		envVars["LOCAL_RANK"] = "0"
		envVars["NPROC_PER_NODE"] = strconv.Itoa(gpusPerNode)

		job := &scheduler.Job{
			ID: fmt.Sprintf("%s-r%d", groupID, rank), GroupID: groupID,
			Requirement: req.CelRequirement, Command: req.Command, SubmitTime: now,
			Priority: adm.effectivePriority, BasePriority: adm.basePriority,
			User: adm.user, Account: adm.account, Partition: adm.partition,
			WalltimeSeconds: adm.walltime, GPUsRequired: gpusPerNode,
			CPUsRequired: adm.cpus, MemoryRequiredMB: adm.memoryMB,
			EnvVars: envVars, MaxRetries: 0, // No retry for distributed
		}
		jobs = append(jobs, job)
		jobIDs = append(jobIDs, job.ID)
	}

	// A gang over its limits on an idle cluster would only wait for the gang timeout and fail.
	if ok, reason := s.policy.AdmitGroup(jobs, map[string]policy.Usage{}, map[string]int{}); !ok {
		return nil, status.Errorf(codes.InvalidArgument, "this job can never start: %s", reason)
	}

	// All ranks or none: a partial gang can never start, and its ranks would sit in the queue. The
	// group is saved with them, because without it nothing starts or times out the ranks.
	defer s.persist.Together()()
	if err := s.state.EnqueueBatch(jobs); err != nil {
		return nil, s.enqueueError("distributed job", err)
	}
	if err := s.state.RegisterGroup(&scheduler.JobGroup{
		GroupID: groupID, JobIDs: jobIDs, NumNodes: numNodes,
		GPUsPerNode: gpusPerNode, MasterPort: masterPort, State: "PENDING",
		CreatedAt: now,
	}); err != nil {
		// Without the group nothing co-schedules the ranks, so take them back out.
		for _, id := range jobIDs {
			s.cancelOrLog(id, "the distributed job could not be saved")
		}
		return nil, leaderRedirect(s, err)
	}
	for rank, id := range jobIDs {
		s.appendLog(id, "INFO", fmt.Sprintf("Distributed job rank %d/%d queued in group %s", rank, numNodes, groupID))
	}
	jobsSubmittedTotal.WithLabelValues(adm.user).Add(float64(numNodes))
	slog.Info("distributed job queued",
		"group_id", groupID, "nodes", numNodes, "gpus_per_node", gpusPerNode, "user", adm.user)
	return &pb.SubmitDistributedJobResponse{GroupId: groupID, JobIds: jobIDs, Status: "QUEUED"}, nil
}

func parseCELRequirement(celStr string) (cpus int, mem int) {
	// Look for cpu_cores >= X or cpu_cores == X or cpu_cores > X
	if matches := celCPURegex.FindStringSubmatch(celStr); len(matches) > 1 {
		cpus, _ = strconv.Atoi(matches[1])
	}
	// Look for total_memory_mb >= X or total_memory_mb == X or total_memory_mb > X
	if matches := celMemRegex.FindStringSubmatch(celStr); len(matches) > 1 {
		mem, _ = strconv.Atoi(matches[1])
	}
	return
}
