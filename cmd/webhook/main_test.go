/*
Copyright 2026 The Tekton Authors

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package main

import (
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	defaultconfig "github.com/tektoncd/pipeline/pkg/apis/config"
	v1 "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
	"knative.dev/pkg/apis"
)

func artifactStorageConfigMap(namespace string, data map[string]string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: defaultconfig.ArtifactStorageConfigName, Namespace: namespace},
		Data:       data,
	}
}

func TestNamespaceArtifactStorageLookup_StartsWithTheFirstLookup(t *testing.T) {
	want := map[string]string{"oci-repository": "registry.example.com/team-a"}
	kubeClient := fake.NewSimpleClientset(artifactStorageConfigMap("team-a", want))

	lookup := newNamespaceArtifactStorageLookup(t.Context(), kubeClient, 10*time.Second)

	// A webhook that validates nothing with enable-artifacts on never looks
	// up, and must not open the watch. Give a watch that was started by
	// mistake the time to show up.
	time.Sleep(200 * time.Millisecond)
	if got := kubeClient.Actions(); len(got) != 0 {
		t.Fatalf("requests before the first lookup = %v, want none", got)
	}

	// The first lookup waits for the cache, so it already finds the ConfigMap.
	if d := cmp.Diff(want, lookup("team-a")); d != "" {
		t.Errorf(`first lookup of "team-a" (-want +got):\n%s`, d)
	}
	if got := lookup("team-b"); got != nil {
		t.Errorf(`lookup of "team-b" = %v, want nil`, got)
	}
	if got := kubeClient.Actions(); len(got) == 0 {
		t.Error("no request after the first lookup, want the cache to be started")
	}
}

func TestNamespaceArtifactStorageLookup_RecoversWhenForbidden(t *testing.T) {
	want := map[string]string{"enabled": "true"}
	kubeClient := fake.NewSimpleClientset(artifactStorageConfigMap("team-a", want))
	// The API server refuses list and watch until forbidden is turned off,
	// as it does when the RBAC rule is missing.
	var forbidden atomic.Bool
	forbidden.Store(true)
	errForbidden := apierrors.NewForbidden(corev1.Resource("configmaps"), "", nil)
	kubeClient.PrependReactor("list", "configmaps", func(ktesting.Action) (bool, runtime.Object, error) {
		if forbidden.Load() {
			return true, nil, errForbidden
		}
		return false, nil, nil
	})
	kubeClient.PrependWatchReactor("configmaps", func(ktesting.Action) (bool, watch.Interface, error) {
		if forbidden.Load() {
			return true, nil, errForbidden
		}
		return false, nil, nil
	})

	lookup := newNamespaceArtifactStorageLookup(t.Context(), kubeClient, 100*time.Millisecond)

	// The lookup gives up after the timeout and finds no namespace level.
	if got := lookup("team-a"); got != nil {
		t.Errorf("lookup while list and watch are forbidden = %v, want nil", got)
	}

	// Once the requests are allowed, lookups find the ConfigMap without a restart.
	forbidden.Store(false)
	deadline := time.Now().Add(10 * time.Second)
	for !cmp.Equal(want, lookup("team-a")) {
		if time.Now().After(deadline) {
			t.Fatalf(`lookup of "team-a" = %v after list and watch were allowed, want %v`, lookup("team-a"), want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestValidate_NoRequestPerValidation checks what the cache is for: once it is
// in sync, validation does not call the API server, however many objects are
// validated.
func TestValidate_NoRequestPerValidation(t *testing.T) {
	// A repository without enabled is rejected. The error shows that the
	// namespace level reached validation.
	kubeClient := fake.NewSimpleClientset(artifactStorageConfigMap("team-a", map[string]string{"oci-repository": "registry.example.com/team-a"}))
	wantErr := `oci-repository is set to "registry.example.com/team-a" but enabled is false`

	// The context that the webhook gives to Validate: the config, here with
	// enable-artifacts on, and the namespace lookup.
	cfg := defaultconfig.FromContextOrDefaults(t.Context())
	cfg.FeatureFlags.EnableArtifacts = true
	lookup := newNamespaceArtifactStorageLookup(t.Context(), kubeClient, 10*time.Second)
	ctx := defaultconfig.WithNamespaceArtifactStorageLookup(defaultconfig.ToContext(t.Context(), cfg), lookup)

	taskSpec := v1.TaskSpec{
		Steps:     []v1.Step{{Name: "build", Image: "busybox", Script: "echo hi"}},
		Artifacts: &v1.ArtifactDeclarations{Outputs: []v1.ArtifactDeclaration{{Name: "image"}}},
	}
	pipelineSpec := v1.PipelineSpec{Tasks: []v1.PipelineTask{{Name: "build", TaskSpec: &v1.EmbeddedTask{TaskSpec: taskSpec}}}}
	meta := metav1.ObjectMeta{Name: "probe", Namespace: "team-a"}
	objects := map[string]apis.Validatable{
		"TaskRun":     &v1.TaskRun{ObjectMeta: meta, Spec: v1.TaskRunSpec{TaskSpec: &taskSpec}},
		"PipelineRun": &v1.PipelineRun{ObjectMeta: meta, Spec: v1.PipelineRunSpec{PipelineSpec: &pipelineSpec}},
		"Pipeline":    &v1.Pipeline{ObjectMeta: meta, Spec: pipelineSpec},
	}
	validateAll := func() {
		for kind, obj := range objects {
			if err := obj.Validate(ctx); err == nil || !strings.Contains(err.Error(), wantErr) {
				t.Fatalf("%s.Validate() = %v, want an error with %q", kind, err, wantErr)
			}
		}
	}
	// The watch is the last request that the cache sends when it starts.
	hasWatchRequest := func() bool {
		for _, action := range kubeClient.Actions() {
			if action.GetVerb() == "watch" {
				return true
			}
		}
		return false
	}

	// The first validation starts the watch. Wait for the watch request, so
	// that every request of the cache is in the count.
	validateAll()
	deadline := time.Now().Add(10 * time.Second)
	for !hasWatchRequest() {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for the watch request of the cache")
		}
		time.Sleep(5 * time.Millisecond)
	}
	requests := len(kubeClient.Actions())

	const rounds = 100
	for range rounds {
		validateAll()
	}
	if got := len(kubeClient.Actions()); got != requests {
		t.Errorf("requests after %d more validations = %d, want %d as before", rounds*len(objects), got, requests)
	}
}
