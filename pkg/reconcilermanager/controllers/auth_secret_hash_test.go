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
	"testing"

	"github.com/GoogleContainerTools/config-sync/pkg/api/configsync"
	"github.com/GoogleContainerTools/config-sync/pkg/api/configsync/v1beta1"
	"github.com/GoogleContainerTools/config-sync/pkg/core"
	"github.com/GoogleContainerTools/config-sync/pkg/core/k8sobjects"
	"github.com/GoogleContainerTools/config-sync/pkg/metadata"
	"github.com/GoogleContainerTools/config-sync/pkg/reconcilermanager"
	"github.com/GoogleContainerTools/config-sync/pkg/rootsync"
	syncerFake "github.com/GoogleContainerTools/config-sync/pkg/syncer/syncertest/fake"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestSecretContentHash(t *testing.T) {
	base := func() *corev1.Secret {
		return &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{UID: "uid-1"},
			Type:       corev1.SecretTypeOpaque,
			Data:       map[string][]byte{"username": []byte("user"), "password": []byte("pass")},
		}
	}
	want := secretContentHash(base())
	require.Len(t, want, secretHashLength)

	metadataOnly := base()
	metadataOnly.Name = "other"
	metadataOnly.ResourceVersion = "42"
	metadataOnly.Annotations = map[string]string{"force-sync": "1"}
	require.Equal(t, want, secretContentHash(metadataOnly), "metadata must not affect the hash")

	dataChanged := base()
	dataChanged.Data["password"] = []byte("rotated")
	require.NotEqual(t, want, secretContentHash(dataChanged))

	typeChanged := base()
	typeChanged.Type = corev1.SecretTypeDockerConfigJson
	require.NotEqual(t, want, secretContentHash(typeChanged))

	// The UID keys the HMAC, so the same content in a recreated Secret hashes
	// differently, and the hash can't be checked without reading the Secret.
	recreated := base()
	recreated.UID = "uid-2"
	require.NotEqual(t, want, secretContentHash(recreated))

	keyAdded := base()
	keyAdded.Data["extra"] = nil
	require.NotEqual(t, want, secretContentHash(keyAdded))

	// Keys and values are length-prefixed, so moving bytes between them changes the hash.
	require.NotEqual(t,
		secretContentHash(&corev1.Secret{Data: map[string][]byte{"ab": []byte("c")}}),
		secretContentHash(&corev1.Secret{Data: map[string][]byte{"a": []byte("bc")}}))
}

// reconcilerTemplateState returns the auth secret hash annotation and the
// generation of the reconciler Deployment.
func reconcilerTemplateState(t *testing.T, r *reconcilerBase, name string) (string, int64) {
	t.Helper()
	dep, err := r.deployment(context.Background(), client.ObjectKey{Namespace: configsync.ControllerNamespace, Name: name})
	require.NoError(t, err)
	annotations := dep.Object["spec"].(map[string]interface{})["template"].(map[string]interface{})["metadata"].(map[string]interface{})["annotations"]
	hash := ""
	if m, ok := annotations.(map[string]interface{}); ok {
		if v, ok := m[metadata.AuthSecretHashAnnotationKey].(string); ok {
			hash = v
		}
	}
	return hash, dep.GetGeneration()
}

// updateSecret applies mutate to the stored Secret.
func updateSecret(t *testing.T, c *syncerFake.Client, secret *corev1.Secret, mutate func(*corev1.Secret)) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(secret), secret))
	mutate(secret)
	require.NoError(t, c.Update(ctx, secret, client.FieldOwner(reconcilermanager.FieldManager)))
}

func TestRepoSyncAuthSecretHash(t *testing.T) {
	// Mock out parseDeployment for testing.
	parseDeployment = helmParsedDeployment
	secretName := "helm-secret"
	ctx := context.Background()

	rs := repoSyncWithHelm(reposyncNs, reposyncName,
		reposyncHelmAuthType(configsync.AuthToken), reposyncHelmSecretRef(secretName))
	reqNamespacedName := namespacedName(rs.Name, rs.Namespace)
	helmSecret := secretObj(t, secretName, configsync.AuthToken, configsync.HelmSource, core.Namespace(rs.Namespace))
	fakeClient, _, testReconciler := setupNSReconciler(t, rs, helmSecret)
	reconcile := func() (string, int64) {
		t.Helper()
		_, err := testReconciler.Reconcile(ctx, reqNamespacedName)
		require.NoError(t, err)
		return reconcilerTemplateState(t, &testReconciler.reconcilerBase, nsReconcilerName)
	}

	// The annotation is the content hash of the user Secret.
	hash, generation := reconcile()
	require.Equal(t, secretContentHash(helmSecret), hash)

	// Reconciling without a Secret change leaves the Deployment alone.
	gotHash, gotGeneration := reconcile()
	require.Equal(t, hash, gotHash)
	require.Equal(t, generation, gotGeneration)

	// A metadata-only change to the Secret doesn't roll the reconciler.
	updateSecret(t, fakeClient, helmSecret, func(s *corev1.Secret) {
		core.SetAnnotation(s, "force-sync", "1")
	})
	gotHash, gotGeneration = reconcile()
	require.Equal(t, hash, gotHash)
	require.Equal(t, generation, gotGeneration)

	// Rotating the credential rolls the reconciler.
	updateSecret(t, fakeClient, helmSecret, func(s *corev1.Secret) {
		s.Data["password"] = []byte("rotated")
	})
	gotHash, gotGeneration = reconcile()
	require.NotEqual(t, hash, gotHash)
	require.Equal(t, secretContentHash(helmSecret), gotHash)
	require.Equal(t, generation+1, gotGeneration)
	generation = gotGeneration

	// Switching to an auth type without a Secret removes the annotation.
	existing := rs.DeepCopy()
	rs.Spec.Helm.Auth = configsync.AuthNone
	rs.Spec.Helm.SecretRef = nil
	require.NoError(t, fakeClient.Patch(ctx, rs, client.MergeFrom(existing), client.FieldOwner(reconcilermanager.FieldManager)))
	gotHash, gotGeneration = reconcile()
	require.Empty(t, gotHash)
	require.Equal(t, generation+1, gotGeneration)
}

func TestRootSyncAuthSecretHash(t *testing.T) {
	// Mock out parseDeployment for testing.
	parseDeployment = helmParsedDeployment
	secretName := "helm-secret"
	ctx := context.Background()

	rs := rootSyncWithHelm(rootsyncName,
		rootsyncHelmAuthType(configsync.AuthToken), rootsyncHelmSecretRef(secretName))
	reqNamespacedName := namespacedName(rs.Name, rs.Namespace)
	helmSecret := secretObj(t, secretName, configsync.AuthToken, configsync.HelmSource, core.Namespace(rs.Namespace))
	fakeClient, _, testReconciler := setupRootReconciler(t, rs, helmSecret)
	reconcile := func() (string, int64) {
		t.Helper()
		_, err := testReconciler.Reconcile(ctx, reqNamespacedName)
		require.NoError(t, err)
		return reconcilerTemplateState(t, &testReconciler.reconcilerBase, rootReconcilerName)
	}

	// The annotation is the content hash of the Secret, which RootSync reads in place.
	hash, generation := reconcile()
	require.Equal(t, secretContentHash(helmSecret), hash)

	// Reconciling without a Secret change leaves the Deployment alone.
	gotHash, gotGeneration := reconcile()
	require.Equal(t, hash, gotHash)
	require.Equal(t, generation, gotGeneration)

	// A metadata-only change to the Secret doesn't roll the reconciler.
	updateSecret(t, fakeClient, helmSecret, func(s *corev1.Secret) {
		core.SetAnnotation(s, "force-sync", "1")
	})
	gotHash, gotGeneration = reconcile()
	require.Equal(t, hash, gotHash)
	require.Equal(t, generation, gotGeneration)

	// Rotating the credential rolls the reconciler.
	updateSecret(t, fakeClient, helmSecret, func(s *corev1.Secret) {
		s.Data["password"] = []byte("rotated")
	})
	gotHash, gotGeneration = reconcile()
	require.NotEqual(t, hash, gotHash)
	require.Equal(t, secretContentHash(helmSecret), gotHash)
	require.Equal(t, generation+1, gotGeneration)
	generation = gotGeneration

	// Switching to an auth type without a Secret removes the annotation.
	existing := rs.DeepCopy()
	rs.Spec.Helm.Auth = configsync.AuthNone
	rs.Spec.Helm.SecretRef = nil
	require.NoError(t, fakeClient.Patch(ctx, rs, client.MergeFrom(existing), client.FieldOwner(reconcilermanager.FieldManager)))
	gotHash, gotGeneration = reconcile()
	require.Empty(t, gotHash)
	require.Equal(t, generation+1, gotGeneration)
}

func TestRootSyncAuthSecretHashGitCACert(t *testing.T) {
	// Mock out parseDeployment for testing.
	parseDeployment = parsedDeployment
	caCertSecretName := "ca-cert"
	ctx := context.Background()

	rs := rootSyncWithGit(rootsyncName, rootsyncRef(gitRevision), rootsyncBranch(branch),
		rootsyncSecretType(configsync.AuthToken), rootsyncSecretRef(secretName),
		rootsyncCACert(configsync.GitSource, caCertSecretName))
	reqNamespacedName := namespacedName(rs.Name, rs.Namespace)
	gitSecret := secretObj(t, secretName, configsync.AuthToken, configsync.GitSource, core.Namespace(rs.Namespace))
	gitSecret.Data[GitSecretConfigKeyTokenUsername] = []byte("test-user")
	certSecret := k8sobjects.SecretObject(caCertSecretName, core.Namespace(rs.Namespace))
	certSecret.Data = map[string][]byte{CACertSecretKey: []byte("test-cert")}
	fakeClient, _, testReconciler := setupRootReconciler(t, rs, gitSecret, certSecret)
	reconcile := func() (string, int64) {
		t.Helper()
		_, err := testReconciler.Reconcile(ctx, reqNamespacedName)
		require.NoError(t, err)
		return reconcilerTemplateState(t, &testReconciler.reconcilerBase, rootReconcilerName)
	}

	// The annotation lists the auth Secret hash, then the CA cert Secret hash.
	hash, generation := reconcile()
	require.Equal(t, secretContentHash(gitSecret)+","+secretContentHash(certSecret), hash)

	// Rotating only the CA cert rolls the reconciler and leaves the auth hash alone.
	updateSecret(t, fakeClient, certSecret, func(s *corev1.Secret) {
		s.Data[CACertSecretKey] = []byte("rotated-cert")
	})
	gotHash, gotGeneration := reconcile()
	require.Equal(t, secretContentHash(gitSecret)+","+secretContentHash(certSecret), gotHash)
	require.NotEqual(t, hash, gotHash)
	require.Equal(t, generation+1, gotGeneration)
}

func TestRepoSyncAuthSecretHashOCI(t *testing.T) {
	// Mock out parseDeployment for testing.
	parseDeployment = parsedDeployment
	secretName := "oci-secret"
	ctx := context.Background()

	rs := repoSyncWithOCI(reposyncNs, reposyncName,
		reposyncOCIAuthType(configsync.AuthToken), reposyncOciSecretRef(secretName))
	reqNamespacedName := namespacedName(rs.Name, rs.Namespace)
	ociSecret := secretObj(t, secretName, configsync.AuthToken, configsync.OciSource, core.Namespace(rs.Namespace))
	fakeClient, _, testReconciler := setupNSReconciler(t, rs, ociSecret)
	reconcile := func() (string, int64) {
		t.Helper()
		_, err := testReconciler.Reconcile(ctx, reqNamespacedName)
		require.NoError(t, err)
		return reconcilerTemplateState(t, &testReconciler.reconcilerBase, nsReconcilerName)
	}

	hash, generation := reconcile()
	require.Equal(t, secretContentHash(ociSecret), hash)

	// Rotating the token rolls the reconciler.
	updateSecret(t, fakeClient, ociSecret, func(s *corev1.Secret) {
		s.Data["token"] = []byte("rotated")
	})
	gotHash, gotGeneration := reconcile()
	require.Equal(t, secretContentHash(ociSecret), gotHash)
	require.NotEqual(t, hash, gotHash)
	require.Equal(t, generation+1, gotGeneration)
}

// TestRootSyncAuthSecretHashMissingSecret covers RootSync Helm token auth, where
// the Secret isn't validated before the Deployment is upserted.
func TestRootSyncAuthSecretHashMissingSecret(t *testing.T) {
	// Mock out parseDeployment for testing.
	parseDeployment = helmParsedDeployment
	secretName := "helm-secret"
	ctx := context.Background()

	rs := rootSyncWithHelm(rootsyncName,
		rootsyncHelmAuthType(configsync.AuthToken), rootsyncHelmSecretRef(secretName))
	reqNamespacedName := namespacedName(rs.Name, rs.Namespace)
	helmSecret := secretObj(t, secretName, configsync.AuthToken, configsync.HelmSource, core.Namespace(rs.Namespace))
	fakeClient, _, testReconciler := setupRootReconciler(t, rs, helmSecret)

	_, err := testReconciler.Reconcile(ctx, reqNamespacedName)
	require.NoError(t, err)
	hash, generation := reconcilerTemplateState(t, &testReconciler.reconcilerBase, rootReconcilerName)
	require.NotEmpty(t, hash)

	// Deleting the Secret fails the reconcile and leaves the running reconciler alone.
	require.NoError(t, fakeClient.Delete(ctx, helmSecret))
	_, err = testReconciler.Reconcile(ctx, reqNamespacedName)
	require.Error(t, err)
	gotHash, gotGeneration := reconcilerTemplateState(t, &testReconciler.reconcilerBase, rootReconcilerName)
	require.Equal(t, hash, gotHash)
	require.Equal(t, generation, gotGeneration)

	// The RootSync reports the missing Secret.
	require.NoError(t, fakeClient.Get(ctx, client.ObjectKeyFromObject(rs), rs))
	stalled := rootsync.GetCondition(rs.Status.Conditions, v1beta1.RootSyncStalled)
	require.NotNil(t, stalled)
	require.Contains(t, stalled.Message, secretName)
}

func TestAuthSecretNames(t *testing.T) {
	testCases := []struct {
		name string
		got  []string
		want []string
	}{
		{
			name: "RootSync helm token",
			got: rootSyncAuthSecretNames(rootSyncWithHelm(rootsyncName,
				rootsyncHelmAuthType(configsync.AuthToken), rootsyncHelmSecretRef("helm-creds"))),
			want: []string{"helm-creds", ""},
		},
		{
			name: "RootSync helm none ignores a stale secretRef",
			got: rootSyncAuthSecretNames(rootSyncWithHelm(rootsyncName,
				rootsyncHelmAuthType(configsync.AuthNone), rootsyncHelmSecretRef("helm-creds"))),
			want: []string{"", ""},
		},
		{
			name: "RootSync git token with CA cert",
			got: rootSyncAuthSecretNames(rootSyncWithGit(rootsyncName,
				rootsyncSecretType(configsync.AuthToken), rootsyncSecretRef("git-creds"),
				rootsyncCACert(configsync.GitSource, "ca-cert"))),
			want: []string{"git-creds", "ca-cert"},
		},
		{
			name: "RepoSync helm token",
			got: repoSyncAuthSecretNames(repoSyncWithHelm(reposyncNs, reposyncName,
				reposyncHelmAuthType(configsync.AuthToken), reposyncHelmSecretRef("helm-creds"))),
			want: []string{"helm-creds", ""},
		},
		{
			name: "RepoSync helm none ignores a stale secretRef",
			got: repoSyncAuthSecretNames(repoSyncWithHelm(reposyncNs, reposyncName,
				reposyncHelmAuthType(configsync.AuthNone), reposyncHelmSecretRef("helm-creds"))),
			want: []string{"", ""},
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, tc.got)
		})
	}
}
