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
	"testing"

	"github.com/GoogleContainerTools/config-sync/pkg/core"
	"github.com/GoogleContainerTools/config-sync/pkg/core/k8sobjects"
	"github.com/GoogleContainerTools/config-sync/pkg/kinds"
	"github.com/GoogleContainerTools/config-sync/pkg/status"
	"github.com/GoogleContainerTools/config-sync/pkg/testing/testerrors"
	"github.com/elliotchance/orderedmap/v2"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/cli-utils/pkg/common"
)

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
		want                    status.Error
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
		},
		{
			// Objects in one implicit Namespace were removed while the other
			// was taken over. Detached Namespaces are never deleted.
			name:                    "two detached to zero, objects still in one namespace",
			previous:                []string{"foo", "bar"},
			previousDetached:        []string{"foo", "bar"},
			current:                 []string{},
			currentObjectNamespaces: []string{"bar"},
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
			current := orderedmap.NewOrderedMap[core.ID, *unstructured.Unstructured]()
			for _, c := range tc.current {
				u := k8sobjects.UnstructuredObject(kinds.Namespace(), core.Name(c))
				current.Set(core.IDOf(u), u)
			}
			for _, ns := range tc.currentObjectNamespaces {
				u := k8sobjects.UnstructuredObject(kinds.ConfigMap(), core.Name("cm"), core.Namespace(ns))
				current.Set(core.IDOf(u), u)
			}

			got := deletesAllNamespaces(previous, current)
			testerrors.AssertEqual(t, got, tc.want)
		})
	}
}
