package watcher

import (
	"fmt"
	"reflect"

	"github.com/google/go-cmp/cmp"
)

// DeepEqualComparator is the default StateComparator. It uses
// github.com/google/go-cmp/cmp to compare the desired and actual state.
// Users can supply cmp.Options (e.g. cmpopts.IgnoreFields,
// cmpopts.SortSlices) for fine-grained control over comparison.
//
// Both inputs to HasDrifted are expected to be in the same shape —
// the fetcher's TransformExternalState normalizes the external API response
// before the comparator is called.
type DeepEqualComparator struct {
	opts cmp.Options
}

// NewDeepEqualComparator creates a DeepEqualComparator with the given
// cmp.Options applied to every comparison.
func NewDeepEqualComparator(opts ...cmp.Option) *DeepEqualComparator {
	return &DeepEqualComparator{opts: opts}
}

// HasDrifted returns true if the desired and actual state differ per
// cmp.Equal, indicating the external resource has drifted from the
// desired Kubernetes state. It returns an error if the two states have
// different types.
func (c *DeepEqualComparator) HasDrifted(desired, actual any) (drifted bool, err error) {
	defer func() {
		if r := recover(); r != nil {
			drifted = false
			err = fmt.Errorf("go-cmp panicked: %v (states with unexported fields "+
				"need cmp.Options such as cmpopts.IgnoreUnexported)", r)
		}
	}()
	if cmp.Equal(desired, actual, c.opts...) {
		return false, nil
	}
	// cmp finds values of different types unequal, whatever they contain. That
	// is a bug in the fetcher, and as drift it would never go away.
	if desired != nil && actual != nil && reflect.TypeOf(desired) != reflect.TypeOf(actual) {
		return false, fmt.Errorf("cannot compare desired state of type %T with external state of type %T: "+
			"GetDesiredState and TransformExternalState must return the same type", desired, actual)
	}
	return true, nil
}

// Diff returns the difference between the desired and actual state.
// A panic in cmp is reported in the returned string.
func (c *DeepEqualComparator) Diff(desired, actual any) (diff string) {
	defer func() {
		if r := recover(); r != nil {
			diff = fmt.Sprintf("diff unavailable: go-cmp panicked: %v", r)
		}
	}()
	return cmp.Diff(desired, actual, c.opts...)
}
