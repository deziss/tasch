package daemon

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"os"
	"sync/atomic"
	"time"

	pb "github.com/deziss/tasch/api/v1"
	"github.com/deziss/tasch/internal/auth"
	"github.com/deziss/tasch/internal/config"
	"github.com/deziss/tasch/internal/ha"
	"github.com/deziss/tasch/internal/jobindex"
	"github.com/deziss/tasch/internal/policy"
	"github.com/deziss/tasch/internal/store"
	"github.com/deziss/tasch/pkg/discovery"
	"github.com/deziss/tasch/pkg/matchmaker"
	"github.com/deziss/tasch/pkg/scheduler"
	"github.com/deziss/tasch/pkg/workspace"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
)

// MasterHandle is returned by StartMaster for shutdown orchestration.
type MasterHandle struct {
	Cancel   func()
	Draining *atomic.Bool
	Queue    *scheduler.GlobalScheduler
}

// --- Startup ---

// restoreGroups registers the groups saved by an earlier run.
func restoreGroups(queue *scheduler.GlobalScheduler, groups []*scheduler.JobGroup, save func(*scheduler.JobGroup) error) {
	for _, g := range groups {
		waiting := 0
		for _, id := range g.JobIDs {
			if job, ok := queue.GetJob(id); ok && job.State == scheduler.StateQueued {
				waiting++
			}
		}
		switch {
		case g.State == "PENDING" && waiting > 0 && waiting == len(g.JobIDs):
			// None of it has started, so it can simply go on waiting. The gang timeout counts
			// from now: it bounds the wait for free nodes, not how long the master was down.
			g.CreatedAt = time.Now()
			if err := save(g); err != nil {
				slog.Error("could not persist group on restore", "group_id", g.GroupID, "error", err)
			}
		case g.State == "PENDING" || g.State == "RUNNING":
			g.State = "FAILED" // Can't resume mid-flight groups
			// Nothing starts a rank without its group, so none may stay in the queue.
			for _, id := range g.JobIDs {
				if job, ok := queue.GetJob(id); ok && job.State == scheduler.StateQueued {
					queue.Cancel(id)
				}
			}
			if err := save(g); err != nil {
				slog.Error("could not persist group on restore", "group_id", g.GroupID, "error", err)
			}
		}
		queue.RegisterGroup(g)
	}
}

// StartMaster initializes and runs the master scheduler.
func StartMaster(cfg *config.Config) (*MasterHandle, error) {
	draining := &atomic.Bool{}

	// Open BoltDB store
	db, err := store.Open(config.StorePath())
	if err != nil {
		return nil, fmt.Errorf("store: %w", err)
	}

	queue := scheduler.NewGlobalScheduler()
	queue.MaxQueueSize = cfg.MaxQueueSize
	fairshare := scheduler.NewFairshareCalculator()
	if cfg.Fairshare.Enabled {
		fairshare.Weights = scheduler.FairshareWeights{
			PerCPUSecond:    cfg.Fairshare.CPUSecondWeight,
			PerGPUSecond:    cfg.Fairshare.GPUSecondWeight,
			PerGBHourMemory: cfg.Fairshare.GBHourMemWeight,
		}
		fairshare.MaxPenalty = cfg.Fairshare.MaxPenalty
	} else {
		// Zero weights mean nothing accrues, so no job is ever penalised.
		fairshare.Weights = scheduler.FairshareWeights{}
		fairshare.MaxPenalty = 0
	}

	persist := store.NewWriter(saveWithMetrics(db))
	cleanDB := func() {
		if err := persist.Close(); err != nil {
			slog.Error("stopped with unsaved changes", "error", err)
		}
		func() { _ = db.Close() }()
	}

	// Restore before wiring the hooks: what was just read needs no saving.
	saved, err := db.LoadJobs()
	if err != nil {
		cleanDB()
		return nil, fmt.Errorf("load saved jobs: %w", err)
	}
	orphaned := restoreJobs(queue, saved)
	index := jobindex.New()
	fillIndex(index, db, saved, historyStart(cfg))
	watchQueue(queue, persist, index)

	groups, err := db.LoadGroups()
	if err != nil {
		cleanDB()
		return nil, fmt.Errorf("load saved groups: %w", err)
	}
	restoreGroups(queue, groups, db.SaveGroup)
	if usage, err := db.LoadFairshare(); err == nil && len(usage) > 0 {
		fairshare.Restore(usage)
		slog.Info("restored fairshare data", "users", len(usage))
	}

	cb := newCircuitBreaker()

	cordons := ha.NewCordons()
	if saved, err := db.LoadCordons(); err == nil && len(saved) > 0 {
		restored := make(map[string]ha.CordonEntry, len(saved))
		for node, data := range saved {
			var entry ha.CordonEntry
			if err := json.Unmarshal(data, &entry); err != nil {
				slog.Warn("could not read persisted cordon", "node", node, "error", err)
				continue
			}
			restored[node] = entry
		}
		cordons.Restore(restored)
		slog.Info("restored cordoned nodes", "count", len(restored))
	}

	reservations := ha.NewReservations()
	if saved, err := db.LoadReservations(); err == nil && len(saved) > 0 {
		restored := make(map[string]ha.Reservation, len(saved))
		for id, data := range saved {
			var r ha.Reservation
			if err := json.Unmarshal(data, &r); err != nil {
				slog.Warn("could not read persisted reservation", "id", id, "error", err)
				continue
			}
			restored[id] = r
		}
		reservations.Restore(restored)
		slog.Info("restored reservations", "count", len(restored))
	}

	// Either apply state changes locally, or replicate them across masters.
	//
	// With HA off this is exactly the previous single-master behaviour and costs nothing. With it
	// on, every mutation goes through the replicated log so a surviving master can take over
	// holding the same queue.
	var stateStore ha.Store = ha.NewDirect(queue, fairshare, cordons, reservations)
	var raftNode *ha.Node
	if cfg.HA.Enabled {
		fsm := ha.NewFSM(queue, fairshare, cordons, reservations)
		raftNode, err = ha.Start(ha.Config{
			NodeID:    cfg.HA.NodeID,
			BindAddr:  cfg.HA.BindAddr,
			DataDir:   cfg.HA.DataDir,
			Peers:     cfg.HA.Peers,
			Bootstrap: cfg.HA.Bootstrap,
		}, fsm)
		if err != nil {
			cleanDB()
			return nil, fmt.Errorf("high availability: %w", err)
		}
		stateStore = ha.NewReplicated(raftNode)
		slog.Warn("running several masters is experimental: an accepted job can be lost during failover, " +
			"and Raft traffic is not encrypted or authenticated; keep its port on a private network")
		slog.Info("high availability enabled", "node_id", cfg.HA.NodeID, "peers", len(cfg.HA.Peers))
	}

	gt := newGPUTracker()

	// The hook may be called as soon as gossip starts, which is before the server exists. Whatever
	// runs then is left from an earlier master, and reapUnclaimedJobs takes care of it.
	var started atomic.Pointer[schedulerServer]
	hooks := &discovery.EventHooks{
		OnJoin: func(string) {
			if srv := started.Load(); srv != nil {
				srv.known.changed()
			}
		},
		OnLeave: func(nodeName string) {
			srv := started.Load()
			if srv == nil {
				return
			}
			srv.known.changed()
			jobs := queue.RunningJobsOnNode(nodeName)
			if len(jobs) == 0 {
				return
			}
			workerLostTotal.Inc()
			slog.Warn("worker left the cluster, failing its jobs", "node", nodeName, "jobs", len(jobs))
			srv.failLostJobs(jobs)
		},
	}

	gossipKey, err := cfg.GossipKey()
	if err != nil {
		return nil, err
	}
	// The master's gossip name follows node_name. It was hardcoded to "master-node", so two
	// masters — or two both-role hosts — collided under one memberlist identity.
	// The master's gossip identity derives from node_name rather than a hardcoded "master-node",
	// which made two masters — or two both-role hosts — collide under one memberlist identity.
	// The "-master" suffix keeps it distinct from the worker running alongside it in "both"
	// mode, which registers under node_name itself.
	masterGossipName := "master-node"
	if cfg.NodeName != "" {
		masterGossipName = config.CanonicalNodeName(cfg.NodeName) + "-master"
	}
	disc, err := discovery.NewNodeDiscovery(masterGossipName, cfg.Ports.Gossip, nil, "", 0, hooks,
		&discovery.Options{EncryptionKey: gossipKey, Profile: cfg.Gossip.Profile})
	if err != nil {
		cleanDB()
		return nil, fmt.Errorf("discovery: %w", err)
	}

	eval, err := matchmaker.NewEvaluator()
	if err != nil {
		_ = disc.Shutdown()
		cleanDB()
		return nil, fmt.Errorf("CEL evaluator: %w", err)
	}

	// Partitions and accounts are compiled here rather than at config load, because a node
	// selector needs the same CEL compiler job requirements use. An invalid one fails the start
	// instead of silently matching no node on every cycle forever.
	pol, err := policy.New(cfg, eval)
	if err != nil {
		_ = disc.Shutdown()
		cleanDB()
		return nil, err
	}

	shutdownCtx, shutdownCancel := context.WithCancel(context.Background())

	// Dispatch rides the authenticated gRPC connection. There is no separate broadcast socket
	// any more, so cfg.Ports.ZMQ is unused and nothing listens on it.
	bus := newDispatchBus()

	srv := &schedulerServer{
		disc: disc, queue: queue, eval: eval, bus: bus, fairshare: fairshare,
		store: db, persist: persist, index: index, cfg: cfg, draining: draining, cb: cb, gpuTracker: gt,
		cordons: cordons, state: stateStore, raftNode: raftNode, policy: pol, reservations: reservations,
		dispatchPending: make(map[string]time.Time),
		logStore:        make(map[string][]*pb.LogMessage), logChannels: make(map[string][]chan *pb.LogMessage),
		adopted: make(map[string]bool),
		ctx:     shutdownCtx,
	}
	srv.known.save = db.SaveNodes
	srv.known.wake = make(chan struct{}, 1)
	if nodes, err := db.LoadNodes(); err != nil {
		slog.Warn("could not load the known nodes; those that are down are not listed", "error", err)
	} else {
		srv.known.restore(nodes)
	}
	started.Store(srv)

	if len(cfg.Partitions) > 0 || len(cfg.Accounts) > 0 {
		slog.Info("scheduling policy active",
			"partitions", len(cfg.Partitions), "accounts", len(cfg.Accounts))
	}
	// Preemption enabled with no preemptible partition acts on nothing, which looks from the
	// outside exactly like preemption being broken. Say which of the two it is.
	if cfg.Preemption.Enabled && !preemptionConfigured(cfg) {
		slog.Warn("preemption is enabled but no partition is marked preemptible, so nothing " +
			"can ever be evicted; set preemptible: true on a partition")
	} else if cfg.Preemption.Enabled {
		slog.Info("preemption active", "priority_margin", cfg.Preemption.PriorityMargin,
			"min_runtime_seconds", cfg.Preemption.MinRuntimeSeconds,
			"max_victims_per_job", cfg.Preemption.MaxVictimsPerJob)
	}

	httpServer := startHealthAndMetrics(srv, cfg)

	go dispatchLoop(shutdownCtx, srv)
	go maintenanceLoop(shutdownCtx, srv)
	go srv.watchNodes(shutdownCtx)
	go historyLoop(shutdownCtx, srv)
	go reapUnclaimedJobs(srv, orphaned)
	go walltimeEnforcer(shutdownCtx, srv)
	go dispatchTimeoutEnforcer(shutdownCtx, srv)
	halfLife := time.Duration(cfg.Fairshare.HalfLifeHours * float64(time.Hour))
	go func() {
		if !cfg.Fairshare.Enabled {
			return
		}
		ticker := time.NewTicker(fairshareInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				if !srv.state.IsLeader() {
					continue
				}
				if err := srv.state.DecayUsage(scheduler.DecayFactorFor(fairshareInterval, halfLife)); err != nil {
					slog.Debug("fairshare decay not replicated", "error", err)
					continue
				}

				// Recompute the penalty on jobs already waiting. It used to be frozen in at
				// submission, so a user who filled the queue and only then became the heaviest
				// consumer kept their whole backlog at its original priority — precisely the
				// case fairshare exists to handle.
				// Resolve the penalties here so every replica applies identical numbers;
				// recomputing them inside each replica would depend on apply-time state.
				penalties := make(map[string]int)
				for user := range fairshare.Snapshot() {
					penalties[user] = fairshare.CalculatePenalty(user)
				}
				if changed, err := srv.state.Reprioritize(penalties); err == nil && changed > 0 {
					slog.Debug("fairshare reprioritised queued jobs", "count", changed)
				}

				if err := db.SaveFairshare(fairshare.Snapshot()); err != nil {
					slog.Error("fairshare persist failed", "error", err)
				}
			case <-shutdownCtx.Done():
				return
			}
		}
	}()

	// gRPC server with optional TLS
	authenticator, err := auth.New(cfg)
	if err != nil {
		shutdownCancel()
		_ = disc.Shutdown()
		bus.Close()
		cleanDB()
		return nil, fmt.Errorf("auth: %w", err)
	}
	authenticator.OnFailure = func(reason string) { authFailuresTotal.WithLabelValues(reason).Inc() }

	var wsMgr *workspace.Manager
	if cfg.Workspace.Enabled {
		slog.Warn("workspaces are experimental: they run as Docker containers on this master, outside " +
			"the scheduler, so quotas and GPU tracking do not see them")
		wsMgr, err = newWorkspaceManager(cfg, db)
		if err != nil {
			shutdownCancel()
			_ = disc.Shutdown()
			bus.Close()
			cleanDB()
			return nil, fmt.Errorf("workspace manager: %w", err)
		}
		interval := time.Duration(cfg.Workspace.CleanupIntervalSeconds) * time.Second
		go wsMgr.RunReaper(shutdownCtx, interval)
	}

	// The HTTP API serves the same service to browsers and to anything preferring JSON. It is
	// started after the authenticator exists, because it enforces exactly the same tokens.
	apiServer := startHTTPAPI(srv, cfg, authenticator, wsMgr)
	if !authenticator.Enabled() {
		slog.Warn("authentication is disabled: any host that can reach the gRPC port can run "+
			"arbitrary commands on every worker; set auth.enabled in the config",
			"grpc_port", cfg.Ports.GRPC)
	}
	var serverOpts []grpc.ServerOption

	var grpcServer *grpc.Server
	if cfg.TLS.Enabled {
		// Refuse to start rather than silently serving plaintext. A missing cert or key used to
		// fall through to an unencrypted listener while the startup banner still announced TLS,
		// so an operator had no way to notice the downgrade.
		if cfg.TLS.CertFile == "" || cfg.TLS.KeyFile == "" {
			shutdownCancel()
			_ = disc.Shutdown()
			bus.Close()
			cleanDB()
			return nil, fmt.Errorf("tls.enabled is true but tls.cert_file and tls.key_file must both be set")
		}
		creds, err := credentials.NewServerTLSFromFile(cfg.TLS.CertFile, cfg.TLS.KeyFile)
		if err != nil {
			shutdownCancel()
			_ = disc.Shutdown()
			bus.Close()
			cleanDB()
			return nil, fmt.Errorf("TLS: %w", err)
		}
		// Require and verify client certificates when a CA is configured. Without this the
		// connection is encrypted but every client is still anonymous, which is what the docs
		// called "mTLS" while the master never asked for a certificate at all.
		if cfg.TLS.CAFile != "" {
			pool := x509.NewCertPool()
			caPEM, readErr := os.ReadFile(cfg.TLS.CAFile)
			if readErr != nil {
				shutdownCancel()
				_ = disc.Shutdown()
				bus.Close()
				cleanDB()
				return nil, fmt.Errorf("TLS: cannot read ca_file %s: %w", cfg.TLS.CAFile, readErr)
			}
			if !pool.AppendCertsFromPEM(caPEM) {
				shutdownCancel()
				_ = disc.Shutdown()
				bus.Close()
				cleanDB()
				return nil, fmt.Errorf("TLS: ca_file %s contains no usable certificates", cfg.TLS.CAFile)
			}
			cert, certErr := tls.LoadX509KeyPair(cfg.TLS.CertFile, cfg.TLS.KeyFile)
			if certErr != nil {
				shutdownCancel()
				_ = disc.Shutdown()
				bus.Close()
				cleanDB()
				return nil, fmt.Errorf("TLS: %w", certErr)
			}
			creds = credentials.NewTLS(&tls.Config{
				Certificates: []tls.Certificate{cert},
				ClientCAs:    pool,
				ClientAuth:   tls.RequireAndVerifyClientCert,
				MinVersion:   tls.VersionTLS12,
			})
			slog.Info("mutual TLS enabled: client certificates required and verified", "ca_file", cfg.TLS.CAFile)
		}
		serverOpts = append(serverOpts, grpc.Creds(creds))
		grpcServer = newGRPCServer(authenticator, serverOpts...)
	} else {
		grpcServer = newGRPCServer(authenticator, serverOpts...)
	}
	pb.RegisterSchedulerServiceServer(grpcServer, srv)

	lis, err := net.Listen("tcp", fmt.Sprintf(":%d", cfg.Ports.GRPC))
	if err != nil {
		shutdownCancel()
		_ = disc.Shutdown()
		bus.Close()
		cleanDB()
		return nil, fmt.Errorf("gRPC listen: %w", err)
	}

	go func() {
		// Join the other masters' gossip so every master sees the same workers. Without this each
		// master forms its own membership view, and a leader can only dispatch to the workers that
		// happened to join it.
		if len(cfg.Gossip.Join) > 0 {
			go func() {
				// Retry: peers may still be starting.
				for attempt := 0; attempt < 10; attempt++ {
					if err := disc.Join(cfg.Gossip.Join); err == nil {
						return
					} else if attempt == 9 {
						slog.Warn("could not join the gossip cluster; this master may not see all workers",
							"seeds", cfg.Gossip.Join, "error", err)
					}
					select {
					case <-time.After(2 * time.Second):
					case <-shutdownCtx.Done():
						return
					}
				}
			}()
		}

		slog.Info("master listening",
			"grpc_port", cfg.Ports.GRPC, "tls", cfg.TLS.Enabled,
			"gossip_port", cfg.Ports.Gossip, "metrics_port", cfg.Ports.Metrics)
		if err := grpcServer.Serve(lis); err != nil {
			slog.Error("gRPC server error", "error", err)
		}
	}()

	return &MasterHandle{
		Cancel: func() {
			shutdownCancel()
			stopGRPC(grpcServer, grpcStopTimeout)
			// The health/metrics server was never shut down: its goroutine and listener outlived
			// the master, the port stayed bound so an in-process restart could not rebind, and
			// /acknowledge_start kept mutating scheduler state after the scheduler was gone.
			shutdownHTTP, cancelHTTP := context.WithTimeout(context.Background(), 5*time.Second)
			if err := httpServer.Shutdown(shutdownHTTP); err != nil {
				slog.Error("health/metrics server shutdown", "error", err)
			}
			cancelHTTP()
			if apiServer != nil {
				shutdownAPI, cancelAPI := context.WithTimeout(context.Background(), 5*time.Second)
				if err := apiServer.Shutdown(shutdownAPI); err != nil {
					slog.Error("http api server shutdown", "error", err)
				}
				cancelAPI()
			}
			bus.Close()
			_ = disc.Shutdown()
			cleanDB()
		},
		Draining: draining,
		Queue:    queue,
	}, nil
}
