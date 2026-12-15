//go:build !linux

package ptysession

// SessionMembers is Linux only; elsewhere there is no cheap way to list a
// session's processes, so only the process groups are signalled.
func SessionMembers(sid int) []int { return nil }

// SessionsMembers is SessionMembers for several session ids.
func SessionsMembers(sids ...int) map[int][]int { return nil }

func scanProcs(sids, pgrps []int) procScan { return procScan{} }

// ownProcs is none: without cgroups there is no telling a process of ours
// from one that has since taken a recycled id.
func ownProcs(cgroup string, pids []int) []int { return nil }

func (s *Session) cgroupRef() string { return "" }

// groupIsOurs is always true: with no scan the group is all there is to go by.
func groupIsOurs(pgrp, sid int, scan procScan) bool { return true }
