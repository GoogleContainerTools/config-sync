// Copyright 2022 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package declared

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/GoogleContainerTools/config-sync/pkg/core"
	"github.com/GoogleContainerTools/config-sync/pkg/core/k8sobjects"
	"github.com/GoogleContainerTools/config-sync/pkg/kinds"
	"github.com/GoogleContainerTools/config-sync/pkg/status"
	"github.com/GoogleContainerTools/config-sync/pkg/testing/testerrors"
	"github.com/elliotchance/orderedmap/v2"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/cli-utils/pkg/common"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// fakeNamespaceReader is a client.Reader that only serves Namespaces and
// counts the Get calls.
type fakeNamespaceReader struct {
	// namespaces are the live Namespaces, by name.
	namespaces map[string]*corev1.Namespace
	// err, if set, is returned by every Get.
	err  error
	gets int
}

var _ client.Reader = &fakeNamespaceReader{}

func (r *fakeNamespaceReader) Get(_ context.Context, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	r.gets++
	if r.err != nil {
		return r.err
	}
	ns, found := r.namespaces[key.Name]
	if !found {
		return apierrors.NewNotFound(corev1.Resource("namespaces"), key.Name)
	}
	out, ok := obj.(*corev1.Namespace)
	if !ok {
		return fmt.Errorf("unexpected type %T", obj)
	}
	ns.DeepCopyInto(out)
	return nil
}

func (r *fakeNamespaceReader) List(context.Context, client.ObjectList, ...client.ListOption) error {
	return errors.New("not implemented")
}

func TestDontDeleteAllNamespaces(t *testing.T) {
	testCases := []struct {
		name     string
		previous []string
		current  []string
		// previousDetached are the previous Namespaces that have the
		// `client.lifecycle.config.k8s.io/deletion: detach` annotation, like
		// implicit Namespaces. They must also be listed in previous.
		previousDetached []string
		// currentObjectNamespaces are the Namespaces of non-Namespace objects
		// in the current set (one ConfigMap is added per Namespace).
		currentObjectNamespaces []string
		// liveStripped are the previous Namespaces that exist on the cluster
		// without the detach annotation, e.g. because another RootSync
		// declared them without it. By default, the live Namespaces match
		// previous.
		liveStripped []string
		// liveMissing are the previous Namespaces that don't exist on the
		// cluster.
		liveMissing []string
		// liveErr, if set, is returned by every live Namespace lookup.
		liveErr error
		// nilReader makes the safeguard run without a NamespaceReader.
		nilReader bool
		// wantGets is the number of live Namespace lookups. Only the cases
		// that pass the in-memory checks look up live Namespaces.
		wantGets int
		want     status.Error
	}{
		{
			name:     "zero to zero",
			previous: []string{},
			current:  []string{},
		},
		{
			name:     "zero to one",
			previous: []string{},
			current:  []string{"foo"},
		},
		{
			name:     "zero to two",
			previous: []string{},
			current:  []string{"foo", "bar"},
		},
		{
			name:     "one to zero",
			previous: []string{},
			current:  []string{},
		},
		{
			name:     "one to one",
			previous: []string{"foo"},
			current:  []string{"foo"},
		},
		{
			name:     "one to two",
			previous: []string{"foo"},
			current:  []string{"foo", "bar"},
		},
		{
			name:     "two to zero",
			previous: []string{"foo", "bar"},
			current:  []string{},
			want:     DeleteAllNamespacesError([]string{"foo", "bar"}),
		},
		{
			name:     "two to one",
			previous: []string{"foo", "bar"},
			current:  []string{"foo"},
		},
		{
			name:     "two to two",
			previous: []string{"foo", "bar"},
			current:  []string{"foo", "bar"},
		},
		{
			// Implicit Namespaces taken over by another RootSync are no longer
			// declared, but this RootSync still manages objects in them.
			name:                    "two detached to zero, objects still in both namespaces",
			previous:                []string{"foo", "bar"},
			previousDetached:        []string{"foo", "bar"},
			current:                 []string{},
			currentObjectNamespaces: []string{"foo", "bar"},
			wantGets:                2,
		},
		{
			// Objects in one implicit Namespace were removed while the other
			// was taken over. Detached Namespaces are never deleted.
			name:                    "two detached to zero, objects still in one namespace",
			previous:                []string{"foo", "bar"},
			previousDetached:        []string{"foo", "bar"},
			current:                 []string{},
			currentObjectNamespaces: []string{"bar"},
			wantGets:                2,
		},
		{
			// A misread or empty source would prune every object in them.
			name:             "two detached to zero, no objects",
			previous:         []string{"foo", "bar"},
			previousDetached: []string{"foo", "bar"},
			current:          []string{},
			want:             DeleteAllNamespacesError([]string{"foo", "bar"}),
		},
		{
			name:                    "two detached to zero, objects only in other namespaces",
			previous:                []string{"foo", "bar"},
			previousDetached:        []string{"foo", "bar"},
			current:                 []string{},
			currentObjectNamespaces: []string{"baz"},
			want:                    DeleteAllNamespacesError([]string{"foo", "bar"}),
		},
		{
			// Explicit Namespaces, e.g. a broken overlay dropped every
			// Namespace manifest but kept objects in all of them.
			name:                    "two explicit to zero, objects still in both namespaces",
			previous:                []string{"foo", "bar"},
			current:                 []string{},
			currentObjectNamespaces: []string{"foo", "bar"},
			want:                    DeleteAllNamespacesError([]string{"foo", "bar"}),
		},
		{
			// Explicit Namespaces, e.g. a broken overlay dropped every
			// Namespace manifest but kept an object in one of them. The applier
			// would delete the other Namespace.
			name:                    "two explicit to zero, objects still in one namespace",
			previous:                []string{"foo", "bar"},
			current:                 []string{},
			currentObjectNamespaces: []string{"bar"},
			want:                    DeleteAllNamespacesError([]string{"foo", "bar"}),
		},
		{
			name:                    "detached and explicit to zero, objects still in all namespaces",
			previous:                []string{"foo", "bar", "baz"},
			previousDetached:        []string{"foo", "bar"},
			current:                 []string{},
			currentObjectNamespaces: []string{"foo", "bar", "baz"},
			want:                    DeleteAllNamespacesError([]string{"foo", "bar", "baz"}),
		},
		{
			name:                    "detached and explicit to zero, objects only in detached namespaces",
			previous:                []string{"foo", "bar", "baz"},
			previousDetached:        []string{"foo", "bar"},
			current:                 []string{},
			currentObjectNamespaces: []string{"foo", "bar"},
			want:                    DeleteAllNamespacesError([]string{"foo", "bar", "baz"}),
		},
		{
			name:                    "detached and explicit to zero, objects only in explicit namespace",
			previous:                []string{"foo", "bar", "baz"},
			previousDetached:        []string{"foo", "bar"},
			current:                 []string{},
			currentObjectNamespaces: []string{"baz"},
			want:                    DeleteAllNamespacesError([]string{"foo", "bar", "baz"}),
		},
		{
			name:                    "three detached to zero, objects still in one namespace",
			previous:                []string{"foo", "bar", "baz"},
			previousDetached:        []string{"foo", "bar", "baz"},
			current:                 []string{},
			currentObjectNamespaces: []string{"baz"},
			wantGets:                3,
		},
		{
			// Another RootSync declared the Namespaces without the detach
			// annotation, which removed it on the cluster (shared field
			// manager). The applier would delete them once they're unused.
			name:                    "two detached to zero, objects still in both namespaces, live annotation removed",
			previous:                []string{"foo", "bar"},
			previousDetached:        []string{"foo", "bar"},
			current:                 []string{},
			currentObjectNamespaces: []string{"foo", "bar"},
			liveStripped:            []string{"foo", "bar"},
			wantGets:                1,
			want:                    DeleteAllNamespacesError([]string{"foo", "bar"}),
		},
		{
			// The applier would delete foo right away, because it's unused.
			// This is also the case when foo only has objects of unknown
			// kind (KNV1021), because those are skipped before the safeguard.
			name:                    "two detached to zero, objects still in one namespace, live annotation removed from the other",
			previous:                []string{"foo", "bar"},
			previousDetached:        []string{"foo", "bar"},
			current:                 []string{},
			currentObjectNamespaces: []string{"bar"},
			liveStripped:            []string{"foo"},
			wantGets:                1,
			want:                    DeleteAllNamespacesError([]string{"foo", "bar"}),
		},
		{
			name:                    "two detached to zero, objects still in one namespace, live annotation removed from it",
			previous:                []string{"foo", "bar"},
			previousDetached:        []string{"foo", "bar"},
			current:                 []string{},
			currentObjectNamespaces: []string{"bar"},
			liveStripped:            []string{"bar"},
			wantGets:                2,
			want:                    DeleteAllNamespacesError([]string{"foo", "bar"}),
		},
		{
			// A missing Namespace can't be deleted.
			name:                    "two detached to zero, objects still in one namespace, other namespace missing",
			previous:                []string{"foo", "bar"},
			previousDetached:        []string{"foo", "bar"},
			current:                 []string{},
			currentObjectNamespaces: []string{"bar"},
			liveMissing:             []string{"foo"},
			wantGets:                2,
		},
		{
			name:                    "two detached to zero, objects still in both namespaces, both missing",
			previous:                []string{"foo", "bar"},
			previousDetached:        []string{"foo", "bar"},
			current:                 []string{},
			currentObjectNamespaces: []string{"foo", "bar"},
			liveMissing:             []string{"foo", "bar"},
			wantGets:                2,
		},
		{
			// Fail closed.
			name:                    "two detached to zero, objects still in both namespaces, lookup error",
			previous:                []string{"foo", "bar"},
			previousDetached:        []string{"foo", "bar"},
			current:                 []string{},
			currentObjectNamespaces: []string{"foo", "bar"},
			liveErr:                 errors.New("connection refused"),
			wantGets:                1,
			want:                    DeleteAllNamespacesError([]string{"foo", "bar"}),
		},
		{
			// Fail closed.
			name:                    "two detached to zero, objects still in both namespaces, forbidden",
			previous:                []string{"foo", "bar"},
			previousDetached:        []string{"foo", "bar"},
			current:                 []string{},
			currentObjectNamespaces: []string{"foo", "bar"},
			liveErr:                 apierrors.NewForbidden(corev1.Resource("namespaces"), "foo", errors.New("denied")),
			wantGets:                1,
			want:                    DeleteAllNamespacesError([]string{"foo", "bar"}),
		},
		{
			// Fail closed.
			name:                    "two detached to zero, objects still in both namespaces, no reader",
			previous:                []string{"foo", "bar"},
			previousDetached:        []string{"foo", "bar"},
			current:                 []string{},
			currentObjectNamespaces: []string{"foo", "bar"},
			nilReader:               true,
			want:                    DeleteAllNamespacesError([]string{"foo", "bar"}),
		},
		{
			// The in-memory check fails first, so there's no lookup.
			name:                    "two explicit to zero, objects still in both namespaces, live detached",
			previous:                []string{"foo", "bar"},
			current:                 []string{},
			currentObjectNamespaces: []string{"foo", "bar"},
			want:                    DeleteAllNamespacesError([]string{"foo", "bar"}),
		},
		{
			name:             "two detached to one, no objects",
			previous:         []string{"foo", "bar"},
			previousDetached: []string{"foo", "bar"},
			current:          []string{"foo"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			previous := orderedmap.NewOrderedMap[core.ID, *unstructured.Unstructured]()
			detached := make(map[string]bool)
			for _, p := range tc.previousDetached {
				detached[p] = true
			}
			for _, p := range tc.previous {
				opts := []core.MetaMutator{core.Name(p)}
				if detached[p] {
					opts = append(opts, core.Annotation(common.LifecycleDeleteAnnotation, common.PreventDeletion))
				}
				u := k8sobjects.UnstructuredObject(kinds.Namespace(), opts...)
				previous.Set(core.IDOf(u), u)
			}
			stripped := make(map[string]bool)
			for _, ns := range tc.liveStripped {
				stripped[ns] = true
			}
			missing := make(map[string]bool)
			for _, ns := range tc.liveMissing {
				missing[ns] = true
			}
			reader := &fakeNamespaceReader{
				namespaces: make(map[string]*corev1.Namespace),
				err:        tc.liveErr,
			}
			for _, p := range tc.previous {
				if missing[p] {
					continue
				}
				var opts []core.MetaMutator
				if detached[p] && !stripped[p] {
					opts = append(opts, core.Annotation(common.LifecycleDeleteAnnotation, common.PreventDeletion))
				}
				reader.namespaces[p] = k8sobjects.NamespaceObject(p, opts...)
			}
			var nsReader client.Reader = reader
			if tc.nilReader {
				nsReader = nil
			}

			current := orderedmap.NewOrderedMap[core.ID, *unstructured.Unstructured]()
			for _, c := range tc.current {
				u := k8sobjects.UnstructuredObject(kinds.Namespace(), core.Name(c))
				current.Set(core.IDOf(u), u)
			}
			for _, ns := range tc.currentObjectNamespaces {
				u := k8sobjects.UnstructuredObject(kinds.ConfigMap(), core.Name("cm"), core.Namespace(ns))
				current.Set(core.IDOf(u), u)
			}

			got := deletesAllNamespaces(context.Background(), previous, current, nsReader)
			testerrors.AssertEqual(t, got, tc.want)
			require.Equal(t, tc.wantGets, reader.gets, "live Namespace lookups")
		})
	}
}
