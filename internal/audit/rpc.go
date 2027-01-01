package audit

// Mode says what a caller does when a record cannot be saved. The zero value is Required, so a
// rule that forgets to choose fails closed.
type Mode int

const (
	// Required makes Record return an error if the record is not on disk.
	Required Mode = iota
	// BestEffort makes Record count and report the failure and return nil, for reads.
	BestEffort
)

// Rule says how one RPC is audited.
type Rule struct {
	Action string
	Mode   Mode
	// DeniedOnly marks calls that clients and workers poll: recording every success would bury
	// the rest and, through retention, push it out. Only refusals are recorded.
	DeniedOnly bool
}

const service = "/v1.SchedulerService/"

// rpcRules has one entry for every RPC in api/v1/scheduler.proto; a test walks the descriptor.
var rpcRules = map[string]Rule{
	service + "SubmitJob":            {Action: "job.submit"},
	service + "SubmitDistributedJob": {Action: "job.submit_distributed"},
	service + "CancelJob":            {Action: "job.cancel"},
	service + "CancelJobs":           {Action: "job.cancel_many"},
	service + "CordonNode":           {Action: "node.cordon"},
	service + "CreateReservation":    {Action: "reservation.create"},
	service + "DeleteReservation":    {Action: "reservation.delete"},
	service + "ForgetNode":           {Action: "node.forget"},

	// Reads of other people's work.
	service + "GetJobStatus":     {Action: "job.read", Mode: BestEffort},
	service + "StreamLogs":       {Action: "job.logs", Mode: BestEffort},
	service + "ListJobs":         {Action: "job.list", Mode: BestEffort},
	service + "ListReservations": {Action: "reservation.list", Mode: BestEffort},
	service + "ListAccounts":     {Action: "account.list", Mode: BestEffort},

	// Workers. Refusing a result because the disk is full would strand the job.
	service + "ReportResult":     {Action: "job.result", Mode: BestEffort},
	service + "WatchDispatch":    {Action: "node.connect", Mode: BestEffort},
	service + "AcknowledgeStart": {Action: "job.start", Mode: BestEffort, DeniedOnly: true},

	// Polled, and they reveal little.
	service + "WorkerStatus":   {Action: "cluster.nodes", Mode: BestEffort, DeniedOnly: true},
	service + "ClusterStatus":  {Action: "cluster.status", Mode: BestEffort, DeniedOnly: true},
	service + "ClusterSummary": {Action: "cluster.summary", Mode: BestEffort, DeniedOnly: true},
	service + "ListPartitions": {Action: "partition.list", Mode: BestEffort, DeniedOnly: true},
	service + "WhoAmI":         {Action: "auth.whoami", Mode: BestEffort, DeniedOnly: true},
}

// RuleFor returns the rule for a full gRPC method name such as "/v1.SchedulerService/SubmitJob".
// An unlisted method gets a Required rule and false.
func RuleFor(method string) (Rule, bool) {
	r, ok := rpcRules[method]
	if !ok {
		return Rule{Action: "rpc.unknown"}, false
	}
	return r, true
}
