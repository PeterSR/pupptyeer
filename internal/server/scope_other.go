//go:build !linux

package server

type scopePlacer struct{}

// newScopePlacer is nil: there are no scopes to place into.
func newScopePlacer() *scopePlacer { return nil }

func (p *scopePlacer) place(pid int, ns, id, command, cwd string, gone <-chan struct{}, late func(scopeRef)) scopeRef {
	return scopeRef{}
}

func (p *scopePlacer) release(ref scopeRef) {}

func (p *scopePlacer) end(refs ...scopeRef) {}

func (p *scopePlacer) close() {}

func (p *scopePlacer) waitLate() {}
