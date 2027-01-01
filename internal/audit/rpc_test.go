package audit

import (
	"testing"

	pb "github.com/deziss/tasch/api/v1"
)

// TestEveryRPCHasAnAuditRule walks the service descriptor, so adding an RPC without deciding how
// it is audited fails here instead of leaving it unrecorded.
func TestEveryRPCHasAnAuditRule(t *testing.T) {
	service := pb.File_scheduler_proto.Services().ByName("SchedulerService")
	if service == nil {
		t.Fatal("SchedulerService is missing from the descriptor")
	}
	methods := service.Methods()
	for i := 0; i < methods.Len(); i++ {
		name := "/" + string(service.FullName()) + "/" + string(methods.Get(i).Name())
		rule, ok := RuleFor(name)
		if !ok || rule.Action == "" {
			t.Errorf("%s has no audit rule", name)
		}
	}
	if got := len(rpcRules); got != methods.Len() {
		t.Errorf("the audit table lists %d methods, the service has %d", got, methods.Len())
	}
}

func TestChangesAreRequiredAndReadsAreNot(t *testing.T) {
	for _, m := range []string{"SubmitJob", "SubmitDistributedJob", "CancelJob", "CancelJobs",
		"CordonNode", "CreateReservation", "DeleteReservation", "ForgetNode"} {
		if r, _ := RuleFor("/v1.SchedulerService/" + m); r.Mode != Required || r.DeniedOnly {
			t.Errorf("%s: rule %+v, want required", m, r)
		}
	}
	for _, m := range []string{"ListJobs", "GetJobStatus", "StreamLogs", "ReportResult"} {
		if r, _ := RuleFor("/v1.SchedulerService/" + m); r.Mode != BestEffort {
			t.Errorf("%s: rule %+v, want best effort", m, r)
		}
	}
}

func TestUnknownMethodIsRequired(t *testing.T) {
	r, ok := RuleFor("/v1.SchedulerService/Nope")
	if ok || r.Mode != Required || r.DeniedOnly || r.Action == "" {
		t.Errorf("unknown method: %+v ok=%v, want a required rule and ok=false", r, ok)
	}
}
