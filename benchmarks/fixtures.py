"""Fixed Go inputs and validation contracts for the R10 comparisons."""

from dataclasses import dataclass


@dataclass(frozen=True)
class Case:
    objective: str
    sources: dict[str, str]
    tests: str = ""
    mutants: tuple[str, ...] = ()
    checks: tuple[str, ...] = ("go", "test", "./...")
    shared_helper: bool = False


CLAMP = """func Clamp(value, min, max int) int {
    if value < min { return min }
    if value > max { return max }
    return value
}
"""

CASES = {
    "bug": Case(
        "Fix Clamp in clamp.go. Return min below the lower bound, max above the upper bound, "
        "and value otherwise. Bounds are ordered. Preserve the signature and existing tests.",
        {"clamp.go": "func Clamp(value, min, max int) int { return 0 }\n"},
        """func TestClamp(t *testing.T) {
    for _, c := range []struct{ value, min, max, want int }{
        {-3, 0, 3, 0}, {8, 0, 3, 3}, {2, 0, 3, 2},
        {-4, -5, -1, -4}, {8, 3, 3, 3}, {-6, -5, -1, -5},
    } {
        if got := Clamp(c.value, c.min, c.max); got != c.want {
            t.Errorf("Clamp(%d,%d,%d) = %d, want %d", c.value, c.min, c.max, got, c.want)
        }
    }
}
""",
    ),
    "unit-tests": Case(
        "Add Go tests for Clamp in clamp_test.go. Cover inputs below and above the bounds "
        "and a value strictly inside the bounds. Keep clamp.go unchanged.",
        {"clamp.go": CLAMP},
        mutants=tuple(CLAMP.replace(old, new) for old, new in (
            ("return min", "return value"),
            ("return max", "return value"),
            ("    return value", "    return min"),
        )),
    ),
    "crud": Case(
        "Implement a zero-value Store for string values in store.go. Create sets a new key and "
        "returns false for a duplicate. Read returns its value and presence. Update and Delete "
        "return false for a missing key. Preserve the existing signatures and tests.",
        {"store.go": """type Store struct { values map[string]string }

func (s *Store) Create(key, value string) bool { return false }
func (s *Store) Read(key string) (string, bool) { return "", false }
func (s *Store) Update(key, value string) bool { return false }
func (s *Store) Delete(key string) bool { return false }
"""},
        """func TestStore(t *testing.T) {
    var s, other Store
    if _, ok := s.Read("a"); ok { t.Fatal("read missing") }
    if s.Update("a", "new") || s.Delete("a") { t.Fatal("mutation of missing key") }
    if !s.Create("a", "old") || s.Create("a", "duplicate") { t.Fatal("create result") }
    if got, ok := s.Read("a"); !ok || got != "old" { t.Fatal("duplicate overwrote data") }
    if _, ok := other.Read("a"); ok { t.Fatal("state shared across stores") }
    if !s.Update("a", "") { t.Fatal("update existing key") }
    if got, ok := s.Read("a"); !ok || got != "" { t.Fatal("missing updated empty value") }
    if !s.Delete("a") || s.Delete("a") { t.Fatal("delete result") }
    if _, ok := s.Read("a"); ok { t.Fatal("deleted key remains") }
    if !s.Create("a", "again") { t.Fatal("re-create result") }
}
""",
    ),
    "refactor": Case(
        "Move the duplicated trimming and lowercasing from label.go and lookup.go into a single "
        "unexported function normalize in normalize.go and call it from both functions. Preserve "
        "the public behavior and signatures of Label and LookupKey and keep existing tests.",
        {
            "label.go": 'import "strings"\n\nfunc Label(value string) string { return "[" + strings.ToLower(strings.TrimSpace(value)) + "]" }\n',
            "lookup.go": 'import "strings"\n\nfunc LookupKey(value string) string { return strings.ToLower(strings.TrimSpace(value)) }\n',
        },
        """func TestNormalizePublicBehavior(t *testing.T) {
    if Label("  GrÜn ") != "[grün]" || LookupKey("  GrÜn ") != "grün" ||
       Label(" ") != "[]" || LookupKey(" ") != "" {
        t.Fatal("normalization behavior changed")
    }
}
""",
        shared_helper=True,
    ),
    "race": Case(
        "Fix concurrent access to the zero-value Counter in counter.go. Calls to Add and Value "
        "can overlap from several goroutines. Keep exact counts, the existing signatures and tests. "
        "The solution must pass go test -race ./... .",
        {"counter.go": """type Counter struct { n int }

func (c *Counter) Add() { c.n++ }
func (c *Counter) Value() int { return c.n }
"""},
        """func TestConcurrentCounter(t *testing.T) {
    var c Counter
    done := make(chan struct{}, 8)
    for i := 0; i < cap(done); i++ {
        go func() {
            for j := 0; j < 1000; j++ {
                c.Add()
                _ = c.Value()
            }
            done <- struct{}{}
        }()
    }
    for i := 0; i < cap(done); i++ { <-done }
    if c.Value() != 8000 { t.Fatalf("got %d, want 8000", c.Value()) }
}
""",
        checks=("go", "test", "-race", "./..."),
    ),
}
