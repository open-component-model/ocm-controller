package controllers

import (
	"testing"

	"github.com/fluxcd/pkg/apis/meta"
	"github.com/fluxcd/pkg/runtime/conditions"
	"github.com/stretchr/testify/assert"
	"sigs.k8s.io/controller-runtime/pkg/event"

	"github.com/open-component-model/ocm-controller/api/v1alpha1"
)

func TestComponentVersionChangedPredicateUpdate(t *testing.T) {
	cv := func(version string, ready bool) *v1alpha1.ComponentVersion {
		obj := &v1alpha1.ComponentVersion{}
		obj.Status.ReconciledVersion = version
		if ready {
			conditions.MarkTrue(obj, meta.ReadyCondition, meta.SucceededReason, "ready")
		} else {
			conditions.MarkFalse(obj, meta.ReadyCondition, v1alpha1.CheckVersionFailedReason, "not ready")
		}

		return obj
	}

	tests := []struct {
		name     string
		old, new *v1alpha1.ComponentVersion
		want     bool
	}{
		{name: "becomes ready with same version", old: cv("v1", false), new: cv("v1", true), want: true},
		{name: "becomes not ready with same version", old: cv("v1", true), new: cv("v1", false), want: true},
		{name: "ready and version unchanged", old: cv("v1", true), new: cv("v1", true), want: false},
		{name: "version changes", old: cv("v1", true), new: cv("v2", true), want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ComponentVersionChangedPredicate{}.Update(event.UpdateEvent{ObjectOld: tt.old, ObjectNew: tt.new})
			assert.Equal(t, tt.want, got)
		})
	}
}
