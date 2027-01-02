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

package controllers

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/GoogleContainerTools/config-sync/pkg/api/configsync"
	"github.com/GoogleContainerTools/config-sync/pkg/api/configsync/v1beta1"
	"github.com/GoogleContainerTools/config-sync/pkg/core"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

// isUpsertedSecret returns true if the provided secret from the
// config-management-system namespace was upserted by the Reconciler
func isUpsertedSecret(rs *v1beta1.RepoSync, secretName string) bool {
	reconcilerName := core.NsReconcilerName(rs.GetNamespace(), rs.GetName())
	if name, ok := getCACertName(rs); ok && useCACert(name) && secretName == ReconcilerResourceName(reconcilerName, name) {
		return true
	}
	if shouldUpsertGitSecret(rs) && secretName == ReconcilerResourceName(reconcilerName, v1beta1.GetSecretName(rs.Spec.Git.SecretRef)) {
		return true
	}
	if shouldUpsertHelmSecret(rs) && secretName == ReconcilerResourceName(reconcilerName, v1beta1.GetSecretName(rs.Spec.Helm.SecretRef)) {
		return true
	}
	if shouldUpsertOciSecret(rs) && secretName == ReconcilerResourceName(reconcilerName, v1beta1.GetSecretName(rs.Spec.Oci.SecretRef)) {
		return true
	}

	return false
}

func getCACertName(rs *v1beta1.RepoSync) (string, bool) {
	switch rs.Spec.SourceType {
	case configsync.GitSource:
		if rs.Spec.Git == nil || rs.Spec.Git.CACertSecretRef == nil {
			return "", false
		}
		return v1beta1.GetSecretName(rs.Spec.Git.CACertSecretRef), true
	case configsync.OciSource:
		if rs.Spec.Oci == nil || rs.Spec.Oci.CACertSecretRef == nil {
			return "", false
		}
		return v1beta1.GetSecretName(rs.Spec.Oci.CACertSecretRef), true
	case configsync.HelmSource:
		if rs.Spec.Helm == nil || rs.Spec.Helm.CACertSecretRef == nil {
			return "", false
		}
		return v1beta1.GetSecretName(rs.Spec.Helm.CACertSecretRef), true
	default:
		return "", false
	}
}

func shouldUpsertGitSecret(rs *v1beta1.RepoSync) bool {
	return rs.Spec.SourceType == configsync.GitSource && rs.Spec.Git != nil && rs.Spec.Git.SecretRef != nil && !SkipForAuth(rs.Spec.Auth)
}

func shouldUpsertHelmSecret(rs *v1beta1.RepoSync) bool {
	return rs.Spec.SourceType == configsync.HelmSource && rs.Spec.Helm != nil && rs.Spec.Helm.SecretRef != nil && !SkipForAuth(rs.Spec.Helm.Auth)
}

func shouldUpsertOciSecret(rs *v1beta1.RepoSync) bool {
	return rs.Spec.SourceType == configsync.OciSource && rs.Spec.Oci != nil && rs.Spec.Oci.SecretRef != nil && !SkipForAuth(rs.Spec.Oci.Auth)
}

// upsertAuthSecret creates or updates the auth secret in the
// config-management-system namespace using an existing secret in the RepoSync
// namespace.
func (r *reconcilerBase) upsertAuthSecret(ctx context.Context, rs *v1beta1.RepoSync, reconcilerRef types.NamespacedName, labelMap map[string]string) (client.ObjectKey, error) {
	rsRef := client.ObjectKeyFromObject(rs)
	switch {
	case shouldUpsertGitSecret(rs):
		nsSecretRef, cmsSecretRef := getSecretRefs(rsRef, reconcilerRef, v1beta1.GetSecretName(rs.Spec.Git.SecretRef))
		userSecret, err := getUserSecret(ctx, r.client, nsSecretRef)
		if err != nil {
			return cmsSecretRef, fmt.Errorf("user secret required for git client authentication: %w", err)
		}
		_, err = r.upsertSecret(ctx, cmsSecretRef, userSecret, labelMap)
		return cmsSecretRef, err
	case shouldUpsertHelmSecret(rs):
		nsSecretRef, cmsSecretRef := getSecretRefs(rsRef, reconcilerRef, v1beta1.GetSecretName(rs.Spec.Helm.SecretRef))
		userSecret, err := getUserSecret(ctx, r.client, nsSecretRef)
		if err != nil {
			return cmsSecretRef, fmt.Errorf("user secret required for helm client authentication: %w", err)
		}
		_, err = r.upsertSecret(ctx, cmsSecretRef, userSecret, labelMap)
		return cmsSecretRef, err
	case shouldUpsertOciSecret(rs):
		nsSecretRef, cmsSecretRef := getSecretRefs(rsRef, reconcilerRef, v1beta1.GetSecretName(rs.Spec.Oci.SecretRef))
		userSecret, err := getUserSecret(ctx, r.client, nsSecretRef)
		if err != nil {
			return cmsSecretRef, fmt.Errorf("user secret required for oci client authentication: %w", err)
		}
		_, err = r.upsertSecret(ctx, cmsSecretRef, userSecret, labelMap)
		return cmsSecretRef, err
	default:
		// No secret required
		return client.ObjectKey{}, nil
	}
}

// upsertCACertSecret creates or updates the CA cert secret in the
// config-management-system namespace using an existing secret in the RepoSync
// namespace.
func (r *reconcilerBase) upsertCACertSecret(ctx context.Context, rs *v1beta1.RepoSync, reconcilerRef types.NamespacedName, labelMap map[string]string) (client.ObjectKey, error) {
	rsRef := client.ObjectKeyFromObject(rs)
	if secretName, ok := getCACertName(rs); ok && useCACert(secretName) {
		nsSecretRef, cmsSecretRef := getSecretRefs(rsRef, reconcilerRef, secretName)
		userSecret, err := getUserSecret(ctx, r.client, nsSecretRef)
		if err != nil {
			return cmsSecretRef, fmt.Errorf("user secret required for CA cert validation: %w", err)
		}
		_, err = r.upsertSecret(ctx, cmsSecretRef, userSecret, labelMap)
		return cmsSecretRef, err
	}
	// No secret required
	return client.ObjectKey{}, nil
}

func getSecretRefs(rsRef, reconcilerRef client.ObjectKey, secretName string) (nsSecretRef, cmsSecretRef client.ObjectKey) {
	// User managed secret
	nsSecretRef = client.ObjectKey{
		Namespace: rsRef.Namespace,
		Name:      secretName,
	}
	// reconciler-manager managed secret
	cmsSecretRef = client.ObjectKey{
		Namespace: reconcilerRef.Namespace,
		Name:      ReconcilerResourceName(reconcilerRef.Name, secretName),
	}
	return nsSecretRef, cmsSecretRef
}

// getUserSecret gets a user managed secret in the same namespace as the RepoSync.
func getUserSecret(ctx context.Context, c client.Client, nsSecretRef client.ObjectKey) (*corev1.Secret, error) {
	nsSecret := &corev1.Secret{}
	if err := getSecret(ctx, c, nsSecretRef, nsSecret); err != nil {
		if apierrors.IsNotFound(err) {
			return nsSecret, fmt.Errorf(
				"secret %s not found", nsSecretRef)
		}
		return nsSecret, fmt.Errorf("secret %s get failed: %w", nsSecretRef, err)
	}
	return nsSecret, nil
}

// upsertSecret creates or updates a secret in config-management-system
// namespace using an existing user secret.
func (r *reconcilerBase) upsertSecret(ctx context.Context, cmsSecretRef types.NamespacedName, userSecret *corev1.Secret, labelMap map[string]string) (controllerutil.OperationResult, error) {
	cmsSecret := &corev1.Secret{}
	cmsSecret.Name = cmsSecretRef.Name
	cmsSecret.Namespace = cmsSecretRef.Namespace

	r.Logger(ctx).V(3).Info("Upserting managed object",
		logFieldObjectRef, cmsSecretRef.String(),
		logFieldObjectKind, "Secret")
	op, err := CreateOrUpdate(ctx, r.client, cmsSecret, func() error {
		core.AddLabels(cmsSecret, labelMap)
		// Copy user secret data & type to managed secret
		cmsSecret.Data = userSecret.Data
		cmsSecret.Type = userSecret.Type
		return nil
	})
	if err != nil {
		return op, err
	}
	if op != controllerutil.OperationResultNone {
		r.Logger(ctx).Info("Upserting managed object successful",
			logFieldObjectRef, cmsSecretRef.String(),
			logFieldObjectKind, "Secret",
			logFieldOperation, op)
	}
	return op, nil
}

// GetSecretKeys returns the keys that are contained in the Secret.
func GetSecretKeys(ctx context.Context, c client.Client, sRef types.NamespacedName) map[string]bool {
	// namespaceSecret represent secret in reposync.namespace.
	namespaceSecret := &corev1.Secret{}
	if err := getSecret(ctx, c, sRef, namespaceSecret); err != nil {
		return nil
	}
	results := map[string]bool{}
	for k := range namespaceSecret.Data {
		results[k] = true
	}
	return results
}

// getSecret secret using provided namespace and name.
func getSecret(ctx context.Context, c client.Client, sRef types.NamespacedName, secret *corev1.Secret) error {
	return c.Get(ctx, sRef, secret)
}

// secretHashLength is the number of hex characters kept from each Secret's
// HMAC. 64 bits is plenty to detect a change.
const secretHashLength = 16

// secretContentHash returns a truncated HMAC-SHA256 of the Secret's type and
// data, keyed by the Secret's UID.
//
// The result is published as a pod template annotation, which anyone allowed to
// view Deployments can read. A plain hash would let them confirm a guessed
// credential offline. Keying the HMAC by the UID prevents that, because reading
// the UID requires access to the Secret itself. Other metadata is excluded, so
// only a content change or recreating the Secret alters the result.
func secretContentHash(secret *corev1.Secret) string {
	h := hmac.New(sha256.New, []byte(secret.UID))
	h.Write([]byte(fmt.Sprintf("%d:%s", len(secret.Type), secret.Type)))
	for _, key := range slices.Sorted(maps.Keys(secret.Data)) {
		value := secret.Data[key]
		h.Write([]byte(fmt.Sprintf("%d:%s%d:", len(key), key, len(value))))
		h.Write(value)
	}
	return hex.EncodeToString(h.Sum(nil))[:secretHashLength]
}

// secretHashes returns the content hashes of the named Secrets in the given
// namespace, joined by commas, for use as the AuthSecretHashAnnotationKey
// annotation. Empty names are skipped.
//
// A missing Secret is an error rather than skipped. Otherwise a briefly deleted
// Secret would drop its hash, change the pod template, and replace a working
// reconciler with one that can't start.
func (r *reconcilerBase) secretHashes(ctx context.Context, namespace string, names ...string) (string, error) {
	var hashes []string
	for _, name := range names {
		if name == "" {
			continue
		}
		key := client.ObjectKey{Namespace: namespace, Name: name}
		secret := &corev1.Secret{}
		if err := getSecret(ctx, r.client, key, secret); err != nil {
			return "", NewObjectOperationErrorWithKey(err, secret, OperationGet, key)
		}
		hashes = append(hashes, secretContentHash(secret))
	}
	return strings.Join(hashes, ","), nil
}

// SkipForAuth returns true if the passed auth is either 'none' or 'gcenode',
// 'gcpserviceaccount', or 'k8sserviceaccount'.
func SkipForAuth(auth configsync.AuthType) bool {
	switch auth {
	case configsync.AuthNone, configsync.AuthGCENode,
		configsync.AuthGCPServiceAccount, configsync.AuthK8sServiceAccount:
		return true
	default:
		return false
	}
}
