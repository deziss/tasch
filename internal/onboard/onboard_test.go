package onboard

import (
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestHostOnly(t *testing.T) {
	cases := map[string]string{
		"master01":                 "master01",
		"master01:50051":           "master01",
		"10.0.0.5:50051":           "10.0.0.5",
		"10.0.0.5":                 "10.0.0.5",
		"http://master:8080":       "master",
		"https://master.corp:8443": "master.corp",
		"[fe80::1]:50051":          "fe80::1",
		"fe80::1":                  "fe80::1",
		"  master02  ":             "master02",
		"":                         "",
		"fe80::1%eth0":             "fe80::1%eth0",
	}
	for in, want := range cases {
		if got := HostOnly(in); got != want {
			t.Errorf("HostOnly(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestEvaluateW32RecognisesASyncedDomainMember(t *testing.T) {
	out := `
         leap status: No leap warning detected
         server time: 2026-01-15 10:23:45
         last error: 0
         Last Successful Sync Time: 2026-01-15 10:23:40
         Source: DC01.corp.example.com,0x9
         Stratum: 3
`
	src, last, syncd, parsed := evaluateW32(out)
	if !parsed {
		t.Fatal("should have parsed")
	}
	if !syncd {
		t.Errorf("a domain controller source means synchronised; source=%q", src)
	}
	if src != "DC01.corp.example.com,0x9" {
		t.Errorf("source = %q", src)
	}
	if last.IsZero() {
		t.Error("last sync time was not parsed")
	}
}

func TestEvaluateW32FlagsALocalClock(t *testing.T) {
	// This is the configuration that causes the "cluster works then randomly partitions" report.
	for _, src := range []string{"Local CMOS Clock", "Free-running System Clock"} {
		out := "Last Successful Sync Time: 2026-01-15 09:00:00\nSource: " + src + "\nStratum: 1\n"
		_, _, syncd, parsed := evaluateW32(out)
		if !parsed {
			t.Fatalf("should parse output with source %q", src)
		}
		if syncd {
			t.Errorf("source %q must be reported as NOT synchronised", src)
		}
	}
}

func TestEvaluateW32SkipsUnrecognisedOutput(t *testing.T) {
	// A non-English locale must not produce a false "not synchronised" alarm.
	_, _, _, parsed := evaluateW32("Quelle: ntp.mosan.example.de\nStratum: 2\n")
	if parsed {
		t.Error("unrecognised output should report unparsed, which becomes a skip rather than a warning")
	}
}

func TestParseW32TimeAcceptsCommonShapes(t *testing.T) {
	// The exact format depends on locale, which is why several are tried rather than one.
	inputs := []string{"2026-01-15 10:23:40", "1/15/2026 10:23:40 AM", "15-01-2026 10:23:40"}
	for _, in := range inputs {
		if got := parseW32Time(in); got.IsZero() {
			t.Errorf("could not parse the timestamp %q", in)
		}
	}
	for _, in := range []string{"", "-", "never", "n/a"} {
		if got := parseW32Time(in); !got.IsZero() {
			t.Errorf("%q should be \"unknown\", got %v", in, got)
		}
	}
}

func TestParseTimedatectlKeyValues(t *testing.T) {
	fields := parseTimedatectlKeyValues("Timezone=Europe/Berlin\nNTPSynchronized=yes\nLocalRTC=no\n")
	if fields["NTPSynchronized"] != "yes" {
		t.Errorf("NTPSynchronized = %q", fields["NTPSynchronized"])
	}
	if fields["Timezone"] != "Europe/Berlin" {
		t.Errorf("Timezone = %q", fields["Timezone"])
	}
}

func TestScopeRejectsAnUnscopedRule(t *testing.T) {
	// A rule with no source would open an unauthenticated gossip port to the internet. Refusing it is
	// the point of the type.
	if err := (Scope{}).Validate(); err == nil {
		t.Fatal("an empty scope must be rejected")
	}
	if err := (Scope{Subnets: []string{"not-a-cidr"}}).Validate(); err == nil {
		t.Error("an unparseable subnet must be rejected")
	}
	if err := (Scope{Subnets: []string{"10.0.0.0/24", "192.168.1.5"}}).Validate(); err != nil {
		t.Errorf("a CIDR and a bare address should both be accepted: %v", err)
	}
	if err := (Scope{AllowAny: true, Subnets: []string{"10.0.0.0/24"}}).Validate(); err == nil {
		t.Error("--allow-any together with --subnet is ambiguous and should be refused")
	}
	if err := (Scope{AllowAny: true}).Validate(); err != nil {
		t.Errorf("an explicit allow-any is the operator's call: %v", err)
	}
}

func TestRequiredPortsCoversBothGossipProtocols(t *testing.T) {
	// memberlist uses UDP and falls back to TCP on the same port; opening only one produces a node
	// that joins and then fails to propagate state.
	ports := RequiredPorts(7946, 50051, 9090, false)
	seen := map[string]bool{}
	for _, p := range ports {
		seen[p.Protocol+"/"+strconv.Itoa(p.Port)] = true
	}
	for _, want := range []string{"UDP/7946", "TCP/7946", "TCP/50051", "TCP/9090"} {
		if !seen[want] {
			t.Errorf("missing %s in %v", want, seen)
		}
	}
}

func TestRequiredPortsOmitsLoopbackMetrics(t *testing.T) {
	ports := RequiredPorts(7946, 50051, 9090, true)
	for _, p := range ports {
		if p.Port == 9090 {
			t.Error("a metrics port bound to loopback needs no inbound rule")
		}
	}
}

func TestReportExitCodes(t *testing.T) {
	cases := []struct {
		name string
		rep  Report
		want int
	}{
		{"clean", Report{Results: []Result{{Status: StatusOK}}}, 0},
		{"warn only", Report{Results: []Result{{Status: StatusWarn}}}, 0},
		{"port", Report{Results: []Result{{Status: StatusFail, Kind: FailurePort}}}, 2},
		{"dns", Report{Results: []Result{{Status: StatusFail, Kind: FailureDNS}}}, 3},
		{"gossip", Report{Results: []Result{{Status: StatusFail, Kind: FailureGossip}}}, 4},
		{"tls", Report{Results: []Result{{Status: StatusFail, Kind: FailureTLS}}}, 5},
		{"config wins", Report{Results: []Result{
			{Status: StatusFail, Kind: FailurePort},
			{Status: StatusFail, Kind: FailureConfig},
		}}, 1},
		{"unclassified", Report{Results: []Result{{Status: StatusFail}}}, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.rep.ExitCode(); got != tc.want {
				t.Errorf("ExitCode = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestDNSCheckOnAnIPAddressIsSkipped(t *testing.T) {
	// A config that names the master by IP has nothing to resolve; reporting failure there would be
	// wrong, and reporting success would be noise.
	res := CheckDNS(Target{Address: "10.0.0.5:50051"})
	if res.Status != StatusSkip {
		t.Errorf("status = %s, want skip", res.Status)
	}
}

func TestDNSCheckReportsAMissingAddress(t *testing.T) {
	res := CheckDNS(Target{})
	if res.Status != StatusFail || res.Kind != FailureConfig {
		t.Errorf("status = %s/%s, want fail/config", res.Status, res.Kind)
	}
	if res.Hint == "" {
		t.Error("a failure must carry a hint")
	}
}

func TestDNSCheckFailsOnAnUnresolvableName(t *testing.T) {
	// .invalid is reserved and never resolves, so this exercises the failure path without a network.
	res := CheckDNS(Target{Address: "no-such-host.invalid", DialTimeout: 2 * time.Second})
	if res.Status != StatusFail || res.Kind != FailureDNS {
		t.Fatalf("status = %s/%s, want fail/dns", res.Status, res.Kind)
	}
	if !strings.Contains(res.Hint, "nslookup") {
		t.Errorf("hint should name a command an operator can run: %s", res.Hint)
	}
}

func TestRunSkipsPortChecksWhenDNSFailed(t *testing.T) {
	rep := Run(Target{Address: "no-such-host.invalid", GRPCPort: 50051, GossipPort: 7946, DialTimeout: 2 * time.Second})
	if !rep.Failed() {
		t.Fatal("an unresolvable master is a failure")
	}
	skips := 0
	for _, r := range rep.Results {
		if r.Status == StatusSkip && strings.Contains(r.Detail, "DNS") {
			skips++
		}
	}
	if skips < 2 {
		t.Errorf("port checks should be skipped after a DNS failure rather than reporting their own noise; got %d skips", skips)
	}
}

func TestHintsNameTheMachineToFix(t *testing.T) {
	// The whole value of these messages is saying which of the two machines to act on; a hint that
	// only says "check the firewall" leaves the operator guessing.
	tcp := tcpHint("10.0.0.5", 50051, "dial tcp 10.0.0.5:50051: i/o timeout")
	for _, want := range []string{"ON THE MASTER", "50051"} {
		if !strings.Contains(tcp, want) {
			t.Errorf("a timeout hint should contain %q, got:\n%s", want, tcp)
		}
	}
	refused := tcpHint("10.0.0.5", 50051, "dial tcp 10.0.0.5:50051: connectex: No connection could be made because the target machine actively refused it.")
	if !strings.Contains(refused, "Nothing is listening") {
		t.Errorf("a refused connection is a different problem from a dropped one:\n%s", refused)
	}
	udp := gossipUDPHint("10.0.0.5", 7946)
	if !strings.Contains(udp, "7946") || !strings.Contains(strings.ToLower(udp), "master") {
		t.Errorf("the UDP hint should name the port and the machine:\n%s", udp)
	}
}
