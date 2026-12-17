// Copyright 2026 Google LLC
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

package controllers

import (
	"context"
	"fmt"

	"github.com/GoogleContainerTools/config-sync/pkg/api/configsync/v1beta1"
	"github.com/GoogleContainerTools/config-sync/pkg/core"
	"github.com/GoogleContainerTools/config-sync/pkg/kinds"
	"github.com/GoogleContainerTools/config-sync/pkg/metadata"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ReconcilerNameCollisionReason is the reason of the Stalled condition set on
// a RepoSync whose reconciler name is already in use by another RepoSync.
const ReconcilerNameCollisionReason = "ReconcilerNameCollision"

// ReconcilerNameCollisionError indicates that the reconciler objects of a
// RepoSync (the reconciler Deployment, ServiceAccount and copied Secrets in
// config-management-system) already belong to a different RepoSync.
//
// This can happen because core.NsReconcilerName is not injective. For example,
// RepoSync "a/b" and RepoSync "a-b-1/repo-sync" both map to the reconciler
// "ns-reconciler-a-b-1".
type ReconcilerNameCollisionError struct {
	// ReconcilerRef is the key of the reconciler Deployment & ServiceAccount.
	ReconcilerRef types.NamespacedName
	// SyncRef is the key of the RepoSync that was denied the reconciler.
	SyncRef types.NamespacedName
	// OwnerRef is the key of the RepoSync that owns the reconciler,
	// according to the labels on the existing object.
	OwnerRef types.NamespacedName
	// ObjectID is the ID of the existing object owned by OwnerRef.
	ObjectID core.ID
}

// Error implements error.
func (e *ReconcilerNameCollisionError) Error() string {
	return fmt.Sprintf("reconciler name collision: RepoSync %s maps to "+
		"reconciler %q, but %s %s is already managed by RepoSync %s. "+
		"Rename this RepoSync or move it to another namespace so that its "+
		"reconciler name is unique",
		e.SyncRef, e.ReconcilerRef.Name,
		e.ObjectID.Kind, e.ObjectID.ObjectKey, e.OwnerRef)
}

// labeledRepoSyncRef returns the RepoSync identified by the sync name and
// namespace labels that reconciler-manager sets on the objects it creates for a
// RepoSync. It returns false if either label is missing.
//
// The sync kind label is ignored: objects in config-management-system with the
// ns-reconciler prefix are only ever created for RepoSyncs.
func labeledRepoSyncRef(obj client.Object) (types.NamespacedName, bool) {
	labels := obj.GetLabels()
	ref := types.NamespacedName{
		Name:      labels[metadata.SyncNameLabel],
		Namespace: labels[metadata.SyncNamespaceLabel],
	}
	return ref, ref.Name != "" && ref.Namespace != ""
}

// isLabeledForRepoSync returns true if the sync name and namespace labels of
// the object identify the specified RepoSync.
func isLabeledForRepoSync(obj client.Object, rsRef types.NamespacedName) bool {
	ref, found := labeledRepoSyncRef(obj)
	return found && ref == rsRef
}

// isLabeledForOtherRepoSync returns true if the sync name and namespace labels
// of the object identify a RepoSync other than the specified RepoSync.
func isLabeledForOtherRepoSync(obj client.Object, rsRef types.NamespacedName) bool {
	ref, found := labeledRepoSyncRef(obj)
	return found && ref != rsRef
}

// upsertedSecretNames returns the names of the Secrets that reconciler-manager
// copies into config-management-system for the RepoSync.
func upsertedSecretNames(rs *v1beta1.RepoSync, reconcilerName string) []string {
	var names []string
	switch {
	case shouldUpsertGitSecret(rs):
		names = append(names, ReconcilerResourceName(reconcilerName, v1beta1.GetSecretName(rs.Spec.Git.SecretRef)))
	case shouldUpsertHelmSecret(rs):
		names = append(names, ReconcilerResourceName(reconcilerName, v1beta1.GetSecretName(rs.Spec.Helm.SecretRef)))
	case shouldUpsertOciSecret(rs):
		names = append(names, ReconcilerResourceName(reconcilerName, v1beta1.GetSecretName(rs.Spec.Oci.SecretRef)))
	}
	if name, ok := getCACertName(rs); ok && useCACert(name) {
		names = append(names, ReconcilerResourceName(reconcilerName, name))
	}
	return names
}

// checkReconcilerOwnership returns a ReconcilerNameCollisionError if the
// reconciler Deployment, the reconciler ServiceAccount, or any of the specified
// Secrets in config-management-system already belong to a RepoSync other than
// rsRef.
//
// An existing object belongs to another RepoSync if its sync name and namespace
// labels identify a different RepoSync that still exists and maps to the same
// reconciler name. Other objects are adopted by rsRef: objects without these
// labels (for backwards compatibility), objects whose labeled owner no longer
// exists (to recover after the owner is force-deleted), and objects whose labels
// were changed to something invalid (drift is reverted by the next upsert).
//
// Other errors are returned as ObjectOperationError.
func (r *RepoSyncReconciler) checkReconcilerOwnership(ctx context.Context, reconcilerRef, rsRef types.NamespacedName, secretNames ...string) error {
	objs := []client.Object{
		&appsv1.Deployment{},
		&corev1.ServiceAccount{},
	}
	for range secretNames {
		objs = append(objs, &corev1.Secret{})
	}
	for i, obj := range objs {
		key := reconcilerRef
		if i >= 2 {
			key = types.NamespacedName{Namespace: reconcilerRef.Namespace, Name: secretNames[i-2]}
		}
		if err := r.client.Get(ctx, key, obj); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return NewObjectOperationErrorWithKey(err, obj, OperationGet, key)
		}
		ownerRef, found := labeledRepoSyncRef(obj)
		if !found || ownerRef == rsRef {
			// Unlabeled (or partially labeled) objects are adopted.
			// Objects labeled for this RepoSync are already owned.
			continue
		}
		if core.NsReconcilerName(ownerRef.Namespace, ownerRef.Name) != reconcilerRef.Name {
			// The labeled owner would never use this reconciler, so the labels
			// are stale or invalid. Adopt the object.
			continue
		}
		owner := &v1beta1.RepoSync{}
		if err := r.client.Get(ctx, ownerRef, owner); err != nil {
			if apierrors.IsNotFound(err) {
				// The labeled owner was deleted without cleaning up its
				// reconciler (e.g. finalizer removed by hand). Adopt the object.
				continue
			}
			return NewObjectOperationErrorWithKey(err, owner, OperationGet, ownerRef)
		}
		gvk, err := kinds.Lookup(obj, r.scheme)
		if err != nil {
			return err
		}
		return &ReconcilerNameCollisionError{
			ReconcilerRef: reconcilerRef,
			SyncRef:       rsRef,
			OwnerRef:      ownerRef,
			ObjectID:      core.ID{GroupKind: gvk.GroupKind(), ObjectKey: key},
		}
	}
	return nil
}
