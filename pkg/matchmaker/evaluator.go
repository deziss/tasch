package matchmaker

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/google/cel-go/cel"
)

// maxCachedPrograms bounds the compiled-program cache.
//
// The cache is keyed on the raw requirement string, which comes from job submissions, and was
// never evicted: a stream of jobs with distinct requirements retained a compiled AST for each
// one for the master's lifetime. The bound is generous — real clusters reuse a handful of
// expressions — so the cache still hits in every normal workload.
const maxCachedPrograms = 1024

// Evaluator compiles Job requirement expressions and evaluates them against worker advertisements.
type Evaluator struct {
	env   *cel.Env
	mu    sync.RWMutex
	cache map[string]cel.Program
}

// NewEvaluator sets up the Google CEL environment and variables for matchmaking.
func NewEvaluator() (*Evaluator, error) {
	// The "ad" variable represents the worker's attributes
	env, err := cel.NewEnv(
		cel.Variable("ad", cel.MapType(cel.StringType, cel.DynType)),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create CEL environment: %w", err)
	}

	return &Evaluator{
		env:   env,
		cache: make(map[string]cel.Program),
	}, nil
}

// Match evaluates whether a specified job requirement expression is satisfied by the worker ClassAd.
func (e *Evaluator) Match(expression string, adJSON string) (bool, error) {
	e.mu.RLock()
	prg, cached := e.cache[expression]
	e.mu.RUnlock()

	if !cached {
		ast, issues := e.env.Compile(expression)
		if issues != nil && issues.Err() != nil {
			return false, fmt.Errorf("compile error: %w", issues.Err())
		}

		var err error
		prg, err = e.env.Program(ast)
		if err != nil {
			return false, fmt.Errorf("program construction error: %w", err)
		}

		e.mu.Lock()
		// Drop the whole cache rather than tracking recency. Requirements repeat heavily in
		// practice, so the cache refills immediately; the point is only to cap the ceiling.
		if len(e.cache) >= maxCachedPrograms {
			e.cache = make(map[string]cel.Program, maxCachedPrograms)
		}
		e.cache[expression] = prg
		e.mu.Unlock()
	}

	var adMap map[string]interface{}
	if err := json.Unmarshal([]byte(adJSON), &adMap); err != nil {
		return false, fmt.Errorf("failed to unmarshal class ad: %w", err)
	}

	args := map[string]interface{}{
		"ad": adMap,
	}

	out, _, err := prg.Eval(args)
	if err != nil {
		// Treating evaluation errors (e.g., missing fields) as non-matches to prevent scheduler crash.
		return false, nil
	}

	// Enforce that expressions strictly evaluate to boolean results
	if out.Type() != cel.BoolType {
		return false, fmt.Errorf("expression did not evaluate to a boolean")
	}

	return out.Value().(bool), nil
}

// Satisfiable reports whether a compiled requirement could be met by at least one of the given
// worker advertisements, and explains what is available when it cannot.
//
// Validate only proves an expression compiles. `ad.os == "freebsd"` compiles happily and matches
// nothing, so before this the job was accepted, queued, and then silently passed over on every
// scheduling cycle - the single most confusing failure in a mixed-OS cluster, because the cluster is
// healthy and the job is merely unschedulable. Checking against the current advertisements turns that
// into an error at submit time that names the values the cluster actually has.
//
// An empty ad list is not treated as unsatisfiable: a master whose workers have not joined yet, or a
// worker running an older build that advertises fewer attributes, must not have valid submissions
// rejected because of what the master can see right now.
func (e *Evaluator) Satisfiable(expression string, ads []string) error {
	if len(ads) == 0 {
		return nil
	}
	for _, ad := range ads {
		if ad == "" {
			continue
		}
		match, err := e.Match(expression, ad)
		if err != nil {
			// Match already folds evaluation errors into "false"; a real error here is a compile
			// problem, which Validate has rejected before this point.
			return err
		}
		if match {
			return nil
		}
	}
	return &UnsatisfiableError{Requirement: expression, Available: restrict(AvailableValues(ads), ReferencedAttributes(expression))}
}

// restrict keeps only the attributes the requirement actually constrains.
//
// Listing every attribute the cluster advertises would bury the one line that explains the failure
// under a dump of memory sizes and GPU counts.
func restrict(available map[string][]ValueCount, wanted []string) map[string][]ValueCount {
	if len(wanted) == 0 {
		return nil
	}
	out := make(map[string][]ValueCount, len(wanted))
	for _, w := range wanted {
		if v, ok := available[w]; ok {
			out[w] = v
		}
	}
	return out
}

// UnsatisfiableError says a requirement matches no node currently in the cluster.
type UnsatisfiableError struct {
	Requirement string

	// Available maps an attribute name (without the `ad.` prefix) to the value counts the cluster
	// currently advertises for it.
	Available map[string][]ValueCount
}

// ValueCount is how many nodes advertise one value of an attribute.
type ValueCount struct {
	Value string
	Count int
}

func (e *UnsatisfiableError) Error() string {
	if len(e.Available) == 0 {
		return fmt.Sprintf("requirement %q matches no node in the cluster, and no node advertises the "+
			"attributes it constrains", e.Requirement)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "requirement %q can never match: no node in the cluster satisfies it", e.Requirement)
	for _, attr := range sortedAttributes(e.Available) {
		fmt.Fprintf(&b, "\n       %s values: %s", attr, formatValueCounts(e.Available[attr]))
	}
	return b.String()
}

func formatValueCounts(counts []ValueCount) string {
	parts := make([]string, 0, len(counts))
	for _, vc := range counts {
		parts = append(parts, fmt.Sprintf("%s (%d)", vc.Value, vc.Count))
	}
	return strings.Join(parts, ", ")
}

func sortedAttributes(m map[string][]ValueCount) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// AvailableValues indexes the values every node advertises for the attributes a requirement could
// reasonably name. Values are reported as strings because that is how a person reads them; the
// scheduler still compares the typed JSON.
func AvailableValues(ads []string) map[string][]ValueCount {
	counted := make(map[string]map[string]int)
	for _, ad := range ads {
		if ad == "" {
			continue
		}
		var m map[string]interface{}
		if err := json.Unmarshal([]byte(ad), &m); err != nil {
			continue
		}
		for key, val := range m {
			s := renderAttribute(val)
			if s == "" {
				continue
			}
			if counted[key] == nil {
				counted[key] = make(map[string]int)
			}
			counted[key][s]++
		}
	}

	out := make(map[string][]ValueCount, len(counted))
	for key, values := range counted {
		list := make([]ValueCount, 0, len(values))
		for v, c := range values {
			list = append(list, ValueCount{Value: v, Count: c})
		}
		sort.Slice(list, func(i, j int) bool {
			if list[i].Count != list[j].Count {
				return list[i].Count > list[j].Count
			}
			return list[i].Value < list[j].Value
		})
		// An attribute with one distinct value is only worth reporting when the requirement
		// constrains it - which is exactly the single-node-cluster case where "windows (1)" is the
		// whole answer to "why won't my Linux job run?".
		if len(list) >= 1 {
			out[key] = list
		}
	}
	return out
}

// renderAttribute formats a ClassAd value for the "available values" hint.
func renderAttribute(v interface{}) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		if t == "" {
			return ""
		}
		return t
	case bool:
		return strconv.FormatBool(t)
	case float64:
		if t == float64(int64(t)) {
			return strconv.FormatInt(int64(t), 10)
		}
		return strconv.FormatFloat(t, 'g', -1, 64)
	default:
		// Lists and objects are not what a never-match hint is for.
		return ""
	}
}

// ReferencedAttributes lists the `ad.<name>` attributes an expression constrains.
func ReferencedAttributes(expression string) []string {
	found := make(map[string]bool)
	for _, m := range adAttrPattern.FindAllStringSubmatch(stripStringLiterals(expression), -1) {
		if len(m) == 2 {
			found[m[1]] = true
		}
	}
	if len(found) == 0 {
		return nil
	}
	out := make([]string, 0, len(found))
	for k := range found {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// adAttrPattern matches `ad.os`, `ad.gpu_count` and similar attribute references.
var adAttrPattern = regexp.MustCompile(`\bad\.([A-Za-z_][A-Za-z0-9_]*)`)

// stripStringLiterals blanks the contents of double-quoted strings.
//
// Without it, `ad.os == "ad.nonsense"` looks like a reference to an attribute called nonsense, which
// would make the master treat an attribute nobody advertises as though the requirement constrained it.
func stripStringLiterals(expr string) string {
	out := []byte(expr)
	inString, escaped := false, false
	for i := 0; i < len(out); i++ {
		c := out[i]
		switch {
		case escaped:
			escaped = false
		case c == '\\' && inString:
			escaped = true
		case c == '"':
			inString = !inString
		case inString:
			out[i] = ' '
		}
	}
	return string(out)
}

// Validate compiles an expression without evaluating it, so a malformed requirement can be
// rejected when the job is submitted rather than leaving it queued forever with no diagnostic.
func (e *Evaluator) Validate(expression string) error {
	if expression == "" {
		return fmt.Errorf("requirement is empty")
	}
	ast, issues := e.env.Compile(expression)
	if issues != nil && issues.Err() != nil {
		return fmt.Errorf("compile error: %w", issues.Err())
	}
	if ast.OutputType() != cel.BoolType {
		return fmt.Errorf("requirement must evaluate to a boolean, got %s", ast.OutputType())
	}
	return nil
}
