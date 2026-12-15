package server

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// The systemd units a session's processes are filed under (Linux only):
//
//	pupptyeer.slice                         every session of the daemon
//	└─ pupptyeer-<ns>.slice                 one per namespace
//	   └─ pupptyeer-<ns>-<id>.scope         one per session
//
// systemd reads a slice's parent from the dashes in its name, so the
// namespace and id are escaped to contain none of their own. That also makes
// the generation suffix of a reused id (-2, -3, ...) unambiguous.
const rootSlice = "pupptyeer.slice"

// maxUnitName is systemd's limit on a unit name, suffix included.
const maxUnitName = 255

// maxScopeGeneration bounds the scope names tried for one id, the first
// without a suffix.
const maxScopeGeneration = 16

// maxNamePart bounds one escaped namespace or id so that the scope name,
// which holds both plus a generation suffix, always fits in maxUnitName.
const maxNamePart = 116

// unitEscape escapes s as `systemd-escape` does, except that '/' is escaped
// like any other byte instead of becoming '-', which in a slice name would
// open another level of the hierarchy.
func unitEscape(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == ':', c == '_':
			b.WriteByte(c)
		case c == '.' && i > 0:
			b.WriteByte(c)
		default:
			fmt.Fprintf(&b, `\x%02x`, c)
		}
	}
	return b.String()
}

// unitPart escapes s, and when that is too long to fit, replaces it with a
// readable prefix plus a hash of the whole so distinct values stay distinct.
// The hash follows `\h`, which unitEscape never produces (its backslashes are
// always followed by `x`), so no literal value can equal a shortened one.
func unitPart(s string) string {
	esc := unitEscape(s)
	if len(esc) <= maxNamePart {
		return esc
	}
	sum := sha256.Sum256([]byte(s))
	h := hex.EncodeToString(sum[:8])
	prefix := esc[:maxNamePart-len(h)-2]
	// Never cut an escape sequence in half.
	if i := strings.LastIndexByte(prefix, '\\'); i >= 0 && len(prefix)-i < 4 {
		prefix = prefix[:i]
	}
	return prefix + `\h` + h
}

func namespaceSlice(ns string) string {
	return "pupptyeer-" + unitPart(ns) + ".slice"
}

// sessionScope is the scope of the session's generation-th placement: 1 for
// the first, then -2, -3, ... for an id reused while an earlier session's
// scope still holds a surviving process.
func sessionScope(ns, id string, generation int) string {
	suffix := ""
	if generation > 1 {
		suffix = "-" + strconv.Itoa(generation)
	}
	return "pupptyeer-" + unitPart(ns) + "-" + unitPart(id) + suffix + ".scope"
}

// scopeCallTimeout bounds the D-Bus calls of retiring a scope, so a wedged
// user manager cannot hold that up.
const scopeCallTimeout = 5 * time.Second

// placeBudget bounds all the D-Bus calls of placing one new session (start,
// identify, sweep). It stays well under the shortest client call timeout
// (5 s, Python), so a wedged user manager leaves the session unscoped
// instead of failing the create on the client.
const placeBudget = 2 * time.Second

// scopeRef names a session's scope and the namespace whose slice holds it.
// inv is the scope's InvocationID at placement: systemd reuses a unit name
// for the next scope started under it, so only a scope still carrying inv is
// the session's own to kill or stop. cg is its cgroup path.
type scopeRef struct{ unit, ns, inv, cg string }
