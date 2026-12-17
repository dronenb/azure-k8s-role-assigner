package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestArgoCDTargetsGroupsInstancesWithSameAzureTarget(t *testing.T) {
	instances := []argoCDInstanceConfig{
		{
			Name:          "platform",
			Resource:      argoCDResourceConfig{Namespace: "argocd-platform", Name: "argocd"},
			RBACConfigMap: argoCDRBACConfigMapConfig{Name: "argocd-rbac-cm"},
			AppProjects:   argoCDAppProjectsConfig{Enabled: true},
			Azure:         argoCDAzureConfig{ServicePrincipals: "sp-b, sp-a", AppRoleID: "role-a"},
		},
		{
			Name:          "tenancy",
			Resource:      argoCDResourceConfig{Namespace: "argocd-tenancy", Name: "argocd"},
			RBACConfigMap: argoCDRBACConfigMapConfig{Name: "argocd-rbac-cm"},
			AppProjects:   argoCDAppProjectsConfig{Enabled: true},
			Azure:         argoCDAzureConfig{ServicePrincipals: "sp-a,sp-b", AppRoleID: "role-a"},
		},
		{
			Name:          "other",
			Resource:      argoCDResourceConfig{Namespace: "argocd-other", Name: "argocd"},
			RBACConfigMap: argoCDRBACConfigMapConfig{Name: "argocd-rbac-cm"},
			AppProjects:   argoCDAppProjectsConfig{Enabled: true},
			Azure:         argoCDAzureConfig{ServicePrincipals: "sp-c", AppRoleID: "role-a"},
		},
	}

	targets := argoCDTargets(instances)

	require.Len(t, targets, 2)
	assert.Equal(t, "platform", targets[0].Name)
	assert.Equal(t, "sp-a,sp-b", targets[0].ServicePrincipals)
	assert.Equal(t, "role-a", targets[0].AppRoleID)
	require.Len(t, targets[0].Sources, 2)
	assert.Equal(t, "argocd-platform", targets[0].Sources[0].ResourceNamespace)
	assert.Equal(t, "argocd-tenancy", targets[0].Sources[1].ResourceNamespace)

	assert.Equal(t, "other", targets[1].Name)
	assert.Equal(t, "sp-c", targets[1].ServicePrincipals)
	require.Len(t, targets[1].Sources, 1)
}

func TestArgoCDInstancesFromEnvAllowsInstanceWithoutArgoCDResourceName(t *testing.T) {
	t.Setenv("ARGOCD_INSTANCES", `[
		{
			"name": "source-only",
			"resource": {"namespace": "argocd-shared"},
			"azure": {"servicePrincipals": "sp-a", "appRoleId": "role-a"}
		}
	]`)

	instances, err := argoCDInstancesFromEnv()

	require.NoError(t, err)
	require.Len(t, instances, 1)
	assert.Equal(t, "argocd-shared", instances[0].Resource.Namespace)
	assert.Empty(t, instances[0].Resource.Name)
	assert.Equal(t, "argocd-rbac-cm", instances[0].RBACConfigMap.Name)
}

func TestParseServicePrincipalsNormalizesValues(t *testing.T) {
	assert.Equal(t, []string{"sp-a", "sp-b"}, parseServicePrincipals(" sp-b,sp-a,,sp-a "))
}

func TestArgoCDInstancesFromFileSupportsLegacyArrayShape(t *testing.T) {
	path := writeTempArgoCDConfig(t, `
- name: source-only
  resource:
    namespace: argocd-shared
  azure:
    servicePrincipals: sp-a
    appRoleId: role-a
`)

	instances, err := argoCDInstancesFromFile(path)

	require.NoError(t, err)
	require.Len(t, instances, 1)
	assert.Equal(t, "argocd-shared", instances[0].Resource.Namespace)
	assert.Equal(t, "argocd-rbac-cm", instances[0].RBACConfigMap.Name)
}

func TestArgoCDInstancesFromFileAppliesDefaultsToEachInstance(t *testing.T) {
	path := writeTempArgoCDConfig(t, `
defaults:
  resource:
    name: argocd
  rbacConfigMap:
    name: argocd-rbac-cm
  appProjects:
    enabled: true
  azure:
    servicePrincipals: sp-shared
    appRoleId: role-shared
instances:
  - resource:
      namespace: openshift-ford-gitops
  - resource:
      namespace: openshift-ford-gitops-tenancy
  - name: ns-override
    resource:
      namespace: openshift-ford-gitops-ns
    azure:
      servicePrincipals: sp-other
      appRoleId: role-other
`)

	instances, err := argoCDInstancesFromFile(path)

	require.NoError(t, err)
	require.Len(t, instances, 3)

	assert.Equal(t, "instance-0", instances[0].Name)
	assert.Equal(t, "openshift-ford-gitops", instances[0].Resource.Namespace)
	assert.Equal(t, "argocd", instances[0].Resource.Name)
	assert.Equal(t, "argocd-rbac-cm", instances[0].RBACConfigMap.Name)
	assert.True(t, instances[0].AppProjects.Enabled)
	assert.Equal(t, "sp-shared", instances[0].Azure.ServicePrincipals)

	assert.Equal(t, "openshift-ford-gitops-tenancy", instances[1].Resource.Namespace)
	assert.Equal(t, "sp-shared", instances[1].Azure.ServicePrincipals)

	assert.Equal(t, "ns-override", instances[2].Name)
	assert.Equal(t, "openshift-ford-gitops-ns", instances[2].Resource.Namespace)
	assert.Equal(t, "sp-other", instances[2].Azure.ServicePrincipals)
	assert.Equal(t, "role-other", instances[2].Azure.AppRoleID)
}

func TestArgoCDInstancesFromEnvPrefersFileOverJSONBlob(t *testing.T) {
	path := writeTempArgoCDConfig(t, `
- name: from-file
  resource:
    namespace: argocd-from-file
  azure:
    servicePrincipals: sp-a
    appRoleId: role-a
`)
	t.Setenv("ARGOCD_INSTANCES_FILE", path)
	t.Setenv("ARGOCD_INSTANCES", `[{"name":"from-env","resource":{"namespace":"argocd-from-env"},"azure":{"servicePrincipals":"sp-b","appRoleId":"role-b"}}]`)

	instances, err := argoCDInstancesFromEnv()

	require.NoError(t, err)
	require.Len(t, instances, 1)
	assert.Equal(t, "from-file", instances[0].Name)
}

func writeTempArgoCDConfig(t *testing.T, contents string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "argocd-instances.yaml")
	require.NoError(t, os.WriteFile(path, []byte(contents), 0o600))
	return path
}
