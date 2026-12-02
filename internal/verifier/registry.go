package verifier

import (
	"errors"
	"fmt"
	"maps"
	"slices"
)

// Registry is usable at its zero value. Register during assembly before sharing it for concurrent reads.
type Registry struct {
	byKind map[string]Verifier
}

func (r *Registry) Register(v Verifier) error {
	if v == nil {
		return errors.New("verifier: cannot register a nil verifier")
	}
	kind := v.Kind()
	if kind == "" {
		return errors.New("verifier: kind must not be empty")
	}
	if _, exists := r.byKind[kind]; exists {
		return fmt.Errorf("verifier: kind %q is already registered", kind)
	}
	if r.byKind == nil {
		r.byKind = make(map[string]Verifier)
	}
	r.byKind[kind] = v
	return nil
}

func (r *Registry) Get(kind string) (Verifier, bool) {
	v, ok := r.byKind[kind]
	return v, ok
}

// Kinds returns a caller-owned slice in lexical order.
func (r *Registry) Kinds() []string {
	return slices.Sorted(maps.Keys(r.byKind))
}
