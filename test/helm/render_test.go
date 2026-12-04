//go:build helm

// Package helm renders the chart with `helm template` and asserts on the
// user-facing RBAC objects. The Kind e2e install only ever exercises the
// default values, so the non-default combinations — and the exact shape of
// the roles, which the aggregation tests in test/e2e cannot see — are pinned
// here. Requires the helm binary on PATH; run via `make test-helm-render`.
package helm

import (
	"bytes"
	"errors"
	"io"
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/util/yaml"
)

const (
	chartDir    = "../../deploy/helm/stackit-s3-provisioner"
	releaseName = "rbac-test"
	// fullname is what the chart's fullname helper yields for releaseName:
	// the release name does not contain the chart name, so both are joined.
	fullname = releaseName + "-stackit-s3-provisioner"

	bucketGroup = "stackit-bucket.gtrfc.com"
)

type rule struct {
	APIGroups []string `json:"apiGroups"`
	Resources []string `json:"resources"`
	Verbs     []string `json:"verbs"`
}

type envVar struct {
	Name      string `json:"name"`
	Value     string `json:"value"`
	ValueFrom *struct {
		SecretKeyRef *struct {
			Name string `json:"name"`
			Key  string `json:"key"`
		} `json:"secretKeyRef"`
	} `json:"valueFrom"`
}

type container struct {
	Name string   `json:"name"`
	Args []string `json:"args"`
	Env  []envVar `json:"env"`
}

type object struct {
	Kind     string `json:"kind"`
	Metadata struct {
		Name   string            `json:"name"`
		Labels map[string]string `json:"labels"`
	} `json:"metadata"`
	Rules []rule `json:"rules"`
	// Spec reaches the Deployment's container args. Every other kind leaves it
	// zero, which is what an absent field decodes to.
	Spec struct {
		Template struct {
			Spec struct {
				Containers []container `json:"containers"`
			} `json:"spec"`
		} `json:"template"`
	} `json:"spec"`
}

// helmTemplate runs `helm template` with the given --set arguments and returns
// the rendered manifests, helm's stderr and its error.
func helmTemplate(sets ...string) ([]byte, string, error) {
	args := make([]string, 0, 3+2*len(sets))
	args = append(args, "template", releaseName, chartDir)
	for _, s := range sets {
		args = append(args, "--set", s)
	}
	cmd := exec.Command("helm", args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	return out, stderr.String(), err
}

// render runs `helm template` with the given --set arguments and indexes the
// rendered objects by kind/name.
func render(t *testing.T, sets ...string) map[string]object {
	t.Helper()
	out, stderr, err := helmTemplate(sets...)
	require.NoError(t, err, "helm template failed: %s", stderr)

	objs := map[string]object{}
	dec := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(out), 4096)
	for {
		var o object
		err := dec.Decode(&o)
		if errors.Is(err, io.EOF) {
			break
		}
		require.NoError(t, err, "decode rendered manifest")
		if o.Kind == "" { // empty document from a disabled template
			continue
		}
		objs[o.Kind+"/"+o.Metadata.Name] = o
	}
	return objs
}

// verbsFor returns the verbs a ClusterRole grants on one resource of the
// Bucket API group, or nil when the resource is not mentioned at all.
func verbsFor(o object, resource string) []string {
	var verbs []string
	for _, r := range o.Rules {
		if !contains(r.APIGroups, bucketGroup) || !contains(r.Resources, resource) {
			continue
		}
		verbs = append(verbs, r.Verbs...)
	}
	return verbs
}

// manager returns the operator container of the rendered Deployment.
func manager(t *testing.T, objs map[string]object) container {
	t.Helper()
	dep, ok := objs["Deployment/"+fullname]
	require.True(t, ok, "Deployment must be rendered")
	require.Len(t, dep.Spec.Template.Spec.Containers, 1, "expected exactly one container")
	return dep.Spec.Template.Spec.Containers[0]
}

// managerArgs returns the args of the operator container in the rendered
// Deployment.
func managerArgs(t *testing.T, objs map[string]object) []string {
	t.Helper()
	return manager(t, objs).Args
}

// envValue returns the literal value of the named variable, or "" if absent.
func envValue(env []envVar, name string) string {
	for _, e := range env {
		if e.Name == name {
			return e.Value
		}
	}
	return ""
}

// hasArgPrefix reports whether any arg starts with prefix.
func hasArgPrefix(args []string, prefix string) bool {
	for _, a := range args {
		if strings.HasPrefix(a, prefix) {
			return true
		}
	}
	return false
}

func contains(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

func TestDefaultsRenderAggregatedBucketRoles(t *testing.T) {
	objs := render(t)

	view, ok := objs["ClusterRole/"+fullname+"-view"]
	require.True(t, ok, "-view ClusterRole must be rendered by default")
	for _, l := range []string{"aggregate-to-view", "aggregate-to-edit", "aggregate-to-admin"} {
		assert.Equal(t, "true", view.Metadata.Labels["rbac.authorization.k8s.io/"+l], "-view label %s", l)
	}
	assert.ElementsMatch(t, []string{"get", "list", "watch"}, verbsFor(view, "buckets"))
	assert.ElementsMatch(t, []string{"get"}, verbsFor(view, "buckets/status"))
	assert.Nil(t, verbsFor(view, "buckets/finalizers"), "-view must not touch finalizers")

	edit, ok := objs["ClusterRole/"+fullname+"-edit"]
	require.True(t, ok, "-edit ClusterRole must be rendered by default")
	assert.Equal(t, "true", edit.Metadata.Labels["rbac.authorization.k8s.io/aggregate-to-edit"])
	assert.Equal(t, "true", edit.Metadata.Labels["rbac.authorization.k8s.io/aggregate-to-admin"])
	assert.Empty(t, edit.Metadata.Labels["rbac.authorization.k8s.io/aggregate-to-view"],
		"-edit must never aggregate into view")
	assert.ElementsMatch(t, []string{"create", "delete", "deletecollection", "patch", "update"},
		verbsFor(edit, "buckets"), "-edit is an aggregation fragment: write verbs only")
	assert.Nil(t, verbsFor(edit, "buckets/status"), "status is the operator's")
	assert.Nil(t, verbsFor(edit, "buckets/finalizers"), "-edit must not touch finalizers")

	requireOperatorRole(t, objs)
}

func TestCreateFalseRendersNoBucketRoles(t *testing.T) {
	objs := render(t, "bucketRoles.create=false")

	_, hasView := objs["ClusterRole/"+fullname+"-view"]
	_, hasEdit := objs["ClusterRole/"+fullname+"-edit"]
	assert.False(t, hasView, "-view must not be rendered with bucketRoles.create=false")
	assert.False(t, hasEdit, "-edit must not be rendered with bucketRoles.create=false")

	requireOperatorRole(t, objs)
}

// requireOperatorRole pins that the operator's own ClusterRole is untouched by
// the bucketRoles block: rendered, unlabelled, with its full Bucket verbs.
func requireOperatorRole(t *testing.T, objs map[string]object) {
	t.Helper()
	op, ok := objs["ClusterRole/"+fullname]
	require.True(t, ok, "operator ClusterRole must always be rendered")
	for k := range op.Metadata.Labels {
		assert.NotContains(t, k, "aggregate-to", "operator ClusterRole must not be aggregated")
	}
	assert.ElementsMatch(t, []string{"create", "delete", "get", "list", "patch", "update", "watch"},
		verbsFor(op, "buckets"))
	assert.ElementsMatch(t, []string{"get", "patch", "update"}, verbsFor(op, "buckets/status"))
	assert.ElementsMatch(t, []string{"update"}, verbsFor(op, "buckets/finalizers"))
}

// TestServiceAccountKeyArgsRenderTogether pins the two args behind the
// secretName guard. Nothing else renders them: the CI Kind install runs in
// skeleton mode, so without this the whole branch — including the reload
// interval that has to reach the operator for a rotation to be picked up —
// ships untested.
func TestServiceAccountKeyArgsRenderTogether(t *testing.T) {
	withKey := managerArgs(t, render(t,
		"stackit.serviceAccountKey.secretName=my-key",
		"stackit.serviceAccountKey.reloadInterval=2m",
	))
	assert.Contains(t, withKey, "--stackit-sa-key-path=/etc/stackit/sa-key.json")
	assert.Contains(t, withKey, "--stackit-sa-key-reload-interval=2m")

	byDefault := managerArgs(t, render(t, "stackit.serviceAccountKey.secretName=my-key"))
	assert.Contains(t, byDefault, "--stackit-sa-key-reload-interval=30s",
		"the shipped default must reach the operator unchanged")

	// Skeleton mode: no key, therefore nothing to reload and no interval arg.
	skeleton := managerArgs(t, render(t))
	assert.False(t, hasArgPrefix(skeleton, "--stackit-sa-key-path="),
		"skeleton mode must render no key path")
	assert.False(t, hasArgPrefix(skeleton, "--stackit-sa-key-reload-interval="),
		"a reload interval without a key is meaningless and must not be rendered")
}

// TestLogLevelRendersAsEnvOnly pins that logging.level reaches the operator as
// LOGLEVEL, that the shipped default is info, and that the chart renders NO
// --zap-log-level flag: a rendered flag beats the variable, which would make
// `kubectl set env LOGLEVEL=debug` a silent no-op. Without either the binary
// falls back to its own development default, debug, which is exactly what
// this key exists to override.
// TestProjectIDComesFromTheKeySecret pins that projectIdKey reaches the
// operator as STACKIT_PROJECT_ID out of the same Secret as the key, and that
// nothing renders without it or without a key.
func TestProjectIDComesFromTheKeySecret(t *testing.T) {
	withProject := manager(t, render(t,
		"stackit.serviceAccountKey.secretName=my-key",
		"stackit.serviceAccountKey.projectIdKey=project-id"))
	var ref *envVar
	for i := range withProject.Env {
		if withProject.Env[i].Name == "STACKIT_PROJECT_ID" {
			ref = &withProject.Env[i]
		}
	}
	require.NotNil(t, ref, "STACKIT_PROJECT_ID must render when projectIdKey is set")
	require.NotNil(t, ref.ValueFrom)
	require.NotNil(t, ref.ValueFrom.SecretKeyRef)
	assert.Equal(t, "my-key", ref.ValueFrom.SecretKeyRef.Name)
	assert.Equal(t, "project-id", ref.ValueFrom.SecretKeyRef.Key)

	for _, sets := range [][]string{
		{"stackit.serviceAccountKey.secretName=my-key"},
		{"stackit.serviceAccountKey.projectIdKey=project-id"},
	} {
		for _, e := range manager(t, render(t, sets...)).Env {
			assert.NotEqual(t, "STACKIT_PROJECT_ID", e.Name, "rendered with %v", sets)
		}
	}
}

func TestLogLevelRendersAsEnvOnly(t *testing.T) {
	byDefault := manager(t, render(t))
	assert.Equal(t, "info", envValue(byDefault.Env, "LOGLEVEL"),
		"the shipped default must reach the operator unchanged")
	assert.False(t, hasArgPrefix(byDefault.Args, "--zap-log-level"),
		"a rendered flag would override LOGLEVEL")

	overridden := manager(t, render(t, "logging.level=debug"))
	assert.Equal(t, "debug", envValue(overridden.Env, "LOGLEVEL"))
	assert.False(t, hasArgPrefix(overridden.Args, "--zap-log-level"))

	// An integer level stays a string on the wire, or the API server rejects it.
	assert.Equal(t, "2", envValue(manager(t, render(t, "logging.level=2")).Env, "LOGLEVEL"))

	// An empty level must fail the render: the operator reads an empty LOGLEVEL
	// as unset and would silently run at its own default, debug.
	_, stderr, err := helmTemplate("logging.level=")
	require.Error(t, err, "an empty logging.level must not render")
	assert.Contains(t, stderr, "logging.level must be")
}
