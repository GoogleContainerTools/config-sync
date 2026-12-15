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

	"github.com/GoogleContainerTools/config-sync/pkg/core"
	"github.com/GoogleContainerTools/config-sync/pkg/kinds"
	"github.com/GoogleContainerTools/config-sync/pkg/lifecycle"
	"github.com/GoogleContainerTools/config-sync/pkg/status"
	"github.com/elliotchance/orderedmap/v2"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/klog/v2"
	"sigs.k8s.io/cli-utils/pkg/common"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// deletesAllNamespaces is a sanity check that ensures we don't accidentally
// delete all user data because we misread configs from the file system.
//
// Returns an error if:
// 1) previous contains more than 1 Namespace.
// 2) current contains zero Namespaces.
// 3) the exemption below does not apply.
//
// Otherwise returns nil.
//
// Exemption: no error is returned if every previous Namespace has the
// `client.lifecycle.config.k8s.io/deletion: detach` annotation, current still
// declares objects in at least one of the previous Namespaces, AND every
// previous Namespace is either missing from the cluster or still has the
// detach annotation on the cluster.
//
// This avoids a false positive when a RootSync stops declaring Namespaces that
// it still uses, e.g. implicit Namespaces taken over by another RootSync.
// Implicit Namespaces always have the detach annotation, and so do Namespaces
// handed over explicitly. Detached Namespaces are never deleted by the applier,
// so un-declaring them can't delete user data.
//
// The applier checks the annotation on the live Namespace, not the declared
// one, so the live Namespaces are checked too. Another RootSync that declares
// the Namespace without the annotation removes it from the cluster, because
// all reconcilers apply with the same field manager. The live check only runs
// after the in-memory checks pass, so normal syncs make no extra API calls.
//
// The safeguard still fires when:
//   - any previous Namespace lacks the detach annotation, because the applier
//     would delete it. Objects left in one Namespace don't protect the others.
//   - none of the previous Namespaces are used by current objects, e.g. a
//     misread or empty source, which would prune every object in them.
//   - any previous Namespace exists on the cluster without the detach
//     annotation, or can't be read (nsReader is nil or Get fails).
func deletesAllNamespaces(ctx context.Context, previous, current *orderedmap.OrderedMap[core.ID, *unstructured.Unstructured], nsReader client.Reader) status.Error {
	var previousNamespaces []string
	var currentNamespaces []string
	allPreviousPreventDeletion := true
	namespacesInUse := make(map[string]struct{})

	if previous != nil {
		for pair := previous.Front(); pair != nil; pair = pair.Next() {
			if pair.Key.GroupKind == kinds.Namespace().GroupKind() {
				previousNamespaces = append(previousNamespaces, pair.Key.Name)
				if pair.Value == nil || !lifecycle.HasPreventDeletion(pair.Value) {
					allPreviousPreventDeletion = false
				}
			}
		}
	}
	if current != nil {
		for pair := current.Front(); pair != nil; pair = pair.Next() {
			if pair.Key.GroupKind == kinds.Namespace().GroupKind() {
				currentNamespaces = append(currentNamespaces, pair.Key.Name)
			} else if pair.Key.Namespace != "" {
				namespacesInUse[pair.Key.Namespace] = struct{}{}
			}
		}
	}

	if len(currentNamespaces) > 0 || len(previousNamespaces) < 2 {
		return nil
	}
	if allPreviousPreventDeletion &&
		anyNamespaceInUse(previousNamespaces, namespacesInUse) &&
		liveNamespacesPreventDeletion(ctx, nsReader, previousNamespaces) {
		return nil
	}
	return DeleteAllNamespacesError(previousNamespaces)
}

func anyNamespaceInUse(namespaces []string, namespacesInUse map[string]struct{}) bool {
	for _, ns := range namespaces {
		if _, found := namespacesInUse[ns]; found {
			return true
		}
	}
	return false
}

// liveNamespacesPreventDeletion returns true if every Namespace is either
// missing from the cluster or still has the detach annotation on the cluster.
// It fails closed: it returns false if nsReader is nil or a Get fails with an
// error other than NotFound.
func liveNamespacesPreventDeletion(ctx context.Context, nsReader client.Reader, namespaces []string) bool {
	if nsReader == nil {
		klog.Warning("Namespace safeguard: unable to check the live Namespaces: no client")
		return false
	}
	for _, name := range namespaces {
		ns := &corev1.Namespace{}
		err := nsReader.Get(ctx, client.ObjectKey{Name: name}, ns)
		switch {
		case apierrors.IsNotFound(err):
			// Nothing to delete.
			continue
		case err != nil:
			klog.Warningf("Namespace safeguard: unable to get Namespace %q: %v", name, err)
			return false
		case !lifecycle.HasPreventDeletion(ns):
			klog.Infof("Namespace safeguard: Namespace %q exists without the %s: %s annotation",
				name, common.LifecycleDeleteAnnotation, common.PreventDeletion)
			return false
		}
	}
	return true
}

// DeleteAllNamespacesError represents a failsafe error we return to ensure we
// don't accidentally delete all of a user's data. We've had filesystem read
// errors in the past which delete all Namespaces at once.
//
// Thus, we require users to commit a change that deletes all but one Namespace
// before deleting the final one. This is the error we show to prevent us from
// taking such destructive action, and ensuring users know how to tell ACM that
// they really do want to delete all Namespaces.
func DeleteAllNamespacesError(previous []string) status.Error {
	return status.EmptySourceErrorBuilder.Sprintf(
		"New commit would delete all Namespaces %v. "+
			"If this is not a mistake, follow directions for safely deleting all Namespaces.",
		previous).Build()
}
