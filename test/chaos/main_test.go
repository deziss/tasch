//go:build chaos

// Package chaos starts real tasch processes, injects faults and checks what Tasch promised.
//
//	go test -tags chaos ./test/chaos -v                            # short, as on a pull request
//	go test -tags chaos ./test/chaos -v -timeout 3h -chaos.cycles=1000
//	TASCH_BIN=/path/to/tasch go test -tags chaos ./test/chaos -v   # another build
//
// The rules the scenarios check are in ledger_test.go. An error from a submission means its
// outcome is unknown, never that the job is absent.
package chaos

import (
	"flag"
	"fmt"
	"hash/fnv"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

var (
	flagCycles = flag.Int("chaos.cycles", envInt("TASCH_CHAOS_CYCLES", 40),
		"kill cycles over all scenarios together")
	flagDuration = flag.Duration("chaos.duration", envDuration("TASCH_CHAOS_DURATION", 0),
		"run each repeated scenario for this long instead of counting cycles")
	flagSeed = flag.Uint64("chaos.seed", uint64(envInt("TASCH_CHAOS_SEED", 0)),
		"seed of the fault schedule; 0 picks one")
	flagDir = flag.String("chaos.dir", os.Getenv("TASCH_CHAOS_DIR"),
		"where data and logs go; default is the system's temporary directory")
	flagKeep = flag.Bool("chaos.keep", false, "keep data and logs of passing tests too")
	flagSync = flag.Duration("chaos.sync-delay", 2*time.Millisecond,
		"how much slower each fsync is made, to simulate a real disk")
)

// taschBin is the absolute path of the binary under test.
var taschBin string

// kills counts how often a master was killed, over all tests.
var kills atomic.Int64

func TestMain(m *testing.M) {
	flag.Parse()
	os.Exit(run(m))
}

func run(m *testing.M) int {
	if *flagSeed == 0 {
		*flagSeed = uint64(time.Now().UnixNano()) >> 10
	}
	fmt.Printf("chaos: seed %d (repeat the schedule with -chaos.seed=%d)\n", *flagSeed, *flagSeed)

	bin := os.Getenv("TASCH_BIN")
	if bin == "" {
		dir, err := os.MkdirTemp("", "tasch-chaos-bin-")
		if err != nil {
			fmt.Fprintln(os.Stderr, "chaos:", err)
			return 1
		}
		defer func() { _ = os.RemoveAll(dir) }()
		bin = filepath.Join(dir, "tasch")
		build := exec.Command("go", "build", "-trimpath", "-o", bin, "github.com/deziss/tasch/cmd/tasch")
		build.Env = append(os.Environ(), "CGO_ENABLED=0")
		if out, err := build.CombinedOutput(); err != nil {
			fmt.Fprintf(os.Stderr, "chaos: building tasch: %v\n%s", err, out)
			return 1
		}
	}
	// Resolved, because traced processes are recognised by the path of their executable.
	abs, err := filepath.Abs(bin)
	if err == nil {
		abs, err = filepath.EvalSymlinks(abs)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "chaos: TASCH_BIN:", err)
		return 1
	}
	taschBin = abs

	code := m.Run()
	fmt.Printf("chaos: %d master kills, seed %d\n", kills.Load(), *flagSeed)
	return code
}

// rounds says how often a scenario repeats itself.
type rounds struct {
	count int
	until time.Time
}

// share returns this scenario's part of -chaos.cycles. killsPerRound is how many kills one round
// makes, and shards how many copies of the scenario run side by side.
func share(percent, shards, killsPerRound int) rounds {
	if *flagDuration > 0 {
		return rounds{until: time.Now().Add(*flagDuration)}
	}
	n := (*flagCycles*percent + 100*shards*killsPerRound - 1) / (100 * shards * killsPerRound)
	return rounds{count: max(n, 1)}
}

func (r rounds) more(done int) bool {
	if !r.until.IsZero() {
		return done == 0 || time.Now().Before(r.until)
	}
	return done < r.count
}

// shards is how many copies of a repeated scenario run side by side. Short runs use one: the
// scenarios already run next to each other, and a pull request runner has four CPUs.
func shards() int {
	if *flagCycles >= 200 {
		return 4
	}
	return 1
}

// sharded runs a scenario in parallel copies, each with a cluster of its own.
func sharded(t *testing.T, scenario func(t *testing.T, shards int)) {
	n := shards()
	if n == 1 {
		scenario(t, 1)
		return
	}
	for i := range n {
		t.Run(fmt.Sprintf("shard%d", i), func(t *testing.T) {
			t.Parallel()
			scenario(t, n)
		})
	}
}

// newRand gives each test its own schedule, so that it does not depend on which tests run beside it.
func newRand(t *testing.T, stream uint64) *rand.Rand {
	h := fnv.New64a()
	_, _ = h.Write([]byte(t.Name()))
	return rand.New(rand.NewPCG(*flagSeed, h.Sum64()+stream))
}

// between picks a duration in [lo, hi).
func between(rng *rand.Rand, lo, hi time.Duration) time.Duration {
	return lo + time.Duration(rng.Int64N(int64(hi-lo)))
}

// unavailable skips a test whose tools are missing, or fails it where they are required.
func unavailable(t *testing.T, format string, args ...any) {
	t.Helper()
	if os.Getenv("TASCH_REQUIRE_CHAOS") == "1" {
		t.Fatalf("TASCH_REQUIRE_CHAOS=1: "+format, args...)
	}
	t.Skipf(format, args...)
}

func envInt(name string, def int) int {
	if v := os.Getenv(name); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			panic(fmt.Sprintf("%s=%q is not a number", name, v))
		}
		return n
	}
	return def
}

func envDuration(name string, def time.Duration) time.Duration {
	if v := os.Getenv(name); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			panic(fmt.Sprintf("%s=%q is not a duration", name, v))
		}
		return d
	}
	return def
}
