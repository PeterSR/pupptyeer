package ptysession

import (
	"os"
	"strconv"
	"strings"
)

// SessionMembers returns the pids of every process whose session id is sid:
// everything started under a session leader, whichever process group or
// cgroup it moved to since. Best-effort: a process forking while the scan
// runs can be missed.
func SessionMembers(sid int) []int {
	return SessionsMembers(sid)[sid]
}

// OwnSessionMembers is SessionMembers narrowed to the processes still in the
// daemon's own cgroup, for when the session leader may be gone: its id could
// then be a stranger's, whose processes are elsewhere.
func OwnSessionMembers(sid int) []int {
	return ownProcs(unifiedCgroup(os.Getpid()), SessionMembers(sid))
}

// SessionsMembers is SessionMembers for several session ids with one scan of
// /proc, bucketed by session id.
func SessionsMembers(sids ...int) map[int][]int {
	return scanProcs(sids, nil).bySid
}

// scanProcs buckets the processes in /proc whose session id is in sids by
// it, and those whose process group id is in pgrps by that.
func scanProcs(sids, pgrps []int) procScan {
	wantSid := make(map[int]bool, len(sids))
	for _, sid := range sids {
		wantSid[sid] = true
	}
	wantPgrp := make(map[int]bool, len(pgrps))
	for _, g := range pgrps {
		wantPgrp[g] = true
	}
	scan := procScan{bySid: map[int][]int{}, byPgrp: map[int][]int{}}
	entries, err := os.ReadDir("/proc")
	if err != nil || len(wantSid)+len(wantPgrp) == 0 {
		return scan
	}
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		b, err := os.ReadFile("/proc/" + e.Name() + "/stat")
		if err != nil {
			continue
		}
		// The command name is parenthesised and may hold spaces or parens,
		// so fields are counted from the last ')': state, ppid, pgrp, sid.
		s := string(b)
		f := strings.Fields(s[strings.LastIndexByte(s, ')')+1:])
		if len(f) < 4 {
			continue
		}
		if pgrp, err := strconv.Atoi(f[2]); err == nil && wantPgrp[pgrp] {
			scan.byPgrp[pgrp] = append(scan.byPgrp[pgrp], pid)
		}
		if sid, err := strconv.Atoi(f[3]); err == nil && wantSid[sid] {
			scan.bySid[sid] = append(scan.bySid[sid], pid)
		}
	}
	return scan
}

// unifiedCgroup is the cgroup of pid in the unified hierarchy, "" when it
// cannot be read or there is none (pure cgroup v1, where nothing that needs
// it, such as ownProcs, finds anything: there is no v1 fallback).
func unifiedCgroup(pid int) string {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/cgroup")
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(b), "\n") {
		if path, ok := strings.CutPrefix(line, "0::"); ok {
			return path
		}
	}
	return ""
}

// cgroupRef is the cgroup the session's processes belong in: the one set for
// it, else the daemon's own. "" when that cannot be told.
func (s *Session) cgroupRef() string {
	if p := s.cgroup.Load(); p != nil {
		return *p
	}
	return unifiedCgroup(os.Getpid())
}

// ownProcs keeps the pids that are in cgroup, and never this process. With no
// cgroup to compare with it keeps none.
func ownProcs(cgroup string, pids []int) []int {
	if cgroup == "" {
		return nil
	}
	var own []int
	seen := map[int]bool{}
	for _, pid := range pids {
		if seen[pid] || pid == os.Getpid() {
			continue
		}
		seen[pid] = true
		if unifiedCgroup(pid) == cgroup {
			own = append(own, pid)
		}
	}
	return own
}

// groupIsOurs reports whether the scan found a member of process group pgrp
// that belongs to session sid, so the group id has not been reused by a
// stranger since it was read.
func groupIsOurs(pgrp, sid int, scan procScan) bool {
	inSession := map[int]bool{}
	for _, m := range scan.bySid[sid] {
		inSession[m] = true
	}
	for _, m := range scan.byPgrp[pgrp] {
		if inSession[m] {
			return true
		}
	}
	return false
}
