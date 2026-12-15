package server

import (
	"strings"
	"testing"
)

func TestUnitNames(t *testing.T) {
	cases := []struct{ ns, id, slice, scope string }{
		{"default", "3f2a", "pupptyeer-default.slice", "pupptyeer-default-3f2a.scope"},
		// Dashes and slashes are escaped, so neither opens a level of the
		// slice hierarchy nor makes two (ns, id) pairs collide.
		{"my-app", "a-b", `pupptyeer-my\x2dapp.slice`, `pupptyeer-my\x2dapp-a\x2db.scope`},
		{"team/x", "1", `pupptyeer-team\x2fx.slice`, `pupptyeer-team\x2fx-1.scope`},
		{".hidden", "a.b", `pupptyeer-\x2ehidden.slice`, `pupptyeer-\x2ehidden-a.b.scope`},
		{"æ", "id", `pupptyeer-\xc3\xa6.slice`, `pupptyeer-\xc3\xa6-id.scope`},
	}
	for _, c := range cases {
		if got := namespaceSlice(c.ns); got != c.slice {
			t.Errorf("namespaceSlice(%q) = %q, want %q", c.ns, got, c.slice)
		}
		if got := sessionScope(c.ns, c.id, 1); got != c.scope {
			t.Errorf("sessionScope(%q, %q) = %q, want %q", c.ns, c.id, got, c.scope)
		}
	}
}

func TestUnitNames_LongPartsFitAndStayDistinct(t *testing.T) {
	long := strings.Repeat("-", 300)
	a := sessionScope(long, long+"a", 1)
	b := sessionScope(long, long+"b", 1)
	if len(a) > maxUnitName || len(b) > maxUnitName {
		t.Fatalf("scope names too long: %d, %d", len(a), len(b))
	}
	if a == b {
		t.Fatalf("distinct ids collided: %q", a)
	}
	if strings.Count(a, "-") != 2 {
		t.Fatalf("escaped parts leaked a dash: %q", a)
	}
}

func TestUnitNames_GenerationSuffix(t *testing.T) {
	if got, want := sessionScope("default", "3f2a", 2), "pupptyeer-default-3f2a-2.scope"; got != want {
		t.Errorf("generation 2 = %q, want %q", got, want)
	}
	// A suffixed name cannot be another session's first one: escaped parts
	// hold no dash, so a scope name has exactly two of them without a suffix.
	if a, b := sessionScope("ns", "x", 2), sessionScope("ns", "x-2", 1); a == b {
		t.Errorf("generation 2 of x collides with id x-2: %q", a)
	}
	long := strings.Repeat("-", 300)
	if n := len(sessionScope(long, long, maxScopeGeneration)); n > maxUnitName {
		t.Errorf("longest scope name is %d bytes, over the %d limit", n, maxUnitName)
	}
}

func TestUnitNames_ShortenedPartNeverEqualsALiteral(t *testing.T) {
	long := strings.Repeat("a", 300)
	short := unitPart(long)
	// The id that is, literally, what the long one was shortened to.
	if lit := unitPart(short); lit == short {
		t.Fatalf("literal id %q collided with the shortened one", short)
	}
	for i := 0; i < len(short); i++ {
		if short[i] == '\\' && short[i+1] != 'x' && short[i+1] != 'h' {
			t.Fatalf("unexpected escape in %q", short)
		}
	}
	// Whatever unitEscape emits, a backslash is followed by x.
	if esc := unitEscape(short); strings.Contains(esc, `\h`) {
		t.Fatalf("unitEscape produced the hash separator: %q", esc)
	}
}
