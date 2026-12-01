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

package artifactconfig_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/tektoncd/pipeline/internal/artifactconfig"
	"github.com/tektoncd/pipeline/pkg/apis/config"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
)

const (
	// waitTimeout is how long a test waits for the cache to catch up.
	waitTimeout = 10 * time.Second
	// wantSelector is the field selector every request of the cache must carry.
	wantSelector = "metadata.name=" + config.ArtifactStorageConfigName
)

func storageConfigMap(namespace string, data map[string]string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: config.ArtifactStorageConfigName, Namespace: namespace},
		Data:       data,
	}
}

// waitForSync waits for the cache to sync, but no longer than timeout.
func waitForSync(t *testing.T, c *artifactconfig.NamespaceCache, timeout time.Duration) bool {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), timeout)
	defer cancel()
	return c.WaitForSync(ctx)
}

// startCache starts a cache on kubeClient and waits until it is in sync.
func startCache(t *testing.T, kubeClient *fake.Clientset) *artifactconfig.NamespaceCache {
	t.Helper()
	c := artifactconfig.NewNamespaceCache(kubeClient)
	c.Start(t.Context())
	if !waitForSync(t, c, waitTimeout) {
		t.Fatalf("the cache did not sync within %s", waitTimeout)
	}
	return c
}

// eventually fails the test when condition does not become true within waitTimeout.
func eventually(t *testing.T, what string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(waitTimeout)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %s waiting for %s", waitTimeout, what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestNamespaceCache_Get(t *testing.T) {
	teamA := map[string]string{"oci-repository": "registry.example.com/team-a", "enabled": "true"}
	teamB := map[string]string{"inline-threshold": "100"}
	c := startCache(t, fake.NewSimpleClientset(
		storageConfigMap("team-a", teamA),
		storageConfigMap("team-b", teamB),
		// A ConfigMap with another name in the same namespace is not the artifact storage config.
		&corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: "something-else", Namespace: "team-c"},
			Data:       map[string]string{"oci-repository": "registry.example.com/not-this-one"},
		},
	))

	for _, tc := range []struct {
		namespace string
		want      map[string]string
	}{
		{namespace: "team-a", want: teamA},
		{namespace: "team-b", want: teamB},
		{namespace: "team-c", want: nil},
		{namespace: "no-such-namespace", want: nil},
		{namespace: "", want: nil},
	} {
		if d := cmp.Diff(tc.want, c.Get(tc.namespace)); d != "" {
			t.Errorf("Get(%q) (-want +got):\n%s", tc.namespace, d)
		}
	}
}

func TestNamespaceCache_MakesNoRequestBeforeStart(t *testing.T) {
	kubeClient := fake.NewSimpleClientset(storageConfigMap("team-a", map[string]string{"enabled": "true"}))
	c := artifactconfig.NewNamespaceCache(kubeClient)

	if got := c.Get("team-a"); got != nil {
		t.Errorf("Get before Start = %v, want nil", got)
	}
	if waitForSync(t, c, 200*time.Millisecond) {
		t.Error("WaitForSync = true before Start")
	}
	if got := kubeClient.Actions(); len(got) != 0 {
		t.Errorf("requests before Start = %v, want none", got)
	}
}

func TestNamespaceCache_GetReturnsACopy(t *testing.T) {
	want := map[string]string{"oci-repository": "registry.example.com/team-a"}
	c := startCache(t, fake.NewSimpleClientset(storageConfigMap("team-a", want)))

	got := c.Get("team-a")
	if got == nil {
		t.Fatal(`Get("team-a") = nil, want the data of the ConfigMap`)
	}
	got["oci-repository"] = "changed-by-the-caller"

	if d := cmp.Diff(want, c.Get("team-a")); d != "" {
		t.Errorf("Get after the caller changed the returned map (-want +got):\n%s", d)
	}
}

func TestNamespaceCache_OnlyListsAndWatchesByName(t *testing.T) {
	kubeClient := fake.NewSimpleClientset(storageConfigMap("team-a", map[string]string{"enabled": "true"}))
	c := startCache(t, kubeClient)

	hasVerb := func(verb string) bool {
		for _, action := range kubeClient.Actions() {
			if action.GetVerb() == verb {
				return true
			}
		}
		return false
	}
	eventually(t, "the watch request", func() bool { return hasVerb("watch") })

	// Reading the cache must not call the API server. A read that did would
	// show up below as a request that is not a list or a watch.
	for range 100 {
		c.Get("team-a")
		c.Get("team-b")
	}

	for _, action := range kubeClient.Actions() {
		if action.GetResource().Resource != "configmaps" || action.GetNamespace() != metav1.NamespaceAll {
			t.Errorf("unexpected request: %s %s in namespace %q", action.GetVerb(), action.GetResource().Resource, action.GetNamespace())
		}
		switch a := action.(type) {
		case ktesting.ListAction:
			if got := a.GetListRestrictions().Fields.String(); got != wantSelector {
				t.Errorf("list field selector = %q, want %q", got, wantSelector)
			}
		case ktesting.WatchAction:
			if got := a.GetWatchRestrictions().Fields.String(); got != wantSelector {
				t.Errorf("watch field selector = %q, want %q", got, wantSelector)
			}
		default:
			t.Errorf("unexpected request with verb %q, want only list and watch", action.GetVerb())
		}
	}
}

func TestNamespaceCache_FollowsChanges(t *testing.T) {
	kubeClient := fake.NewSimpleClientset()
	// A watch whose events the test sends itself.
	events := watch.NewRaceFreeFake()
	kubeClient.PrependWatchReactor("configmaps", ktesting.DefaultWatchReactor(events, nil))
	c := startCache(t, kubeClient)

	if got := c.Get("team-a"); got != nil {
		t.Fatalf("Get before the ConfigMap exists = %v, want nil", got)
	}

	created := map[string]string{"oci-repository": "registry.example.com/first"}
	events.Add(storageConfigMap("team-a", created))
	eventually(t, "the created ConfigMap", func() bool { return cmp.Equal(created, c.Get("team-a")) })

	updated := map[string]string{"oci-repository": "registry.example.com/second", "enabled": "true"}
	events.Modify(storageConfigMap("team-a", updated))
	eventually(t, "the updated ConfigMap", func() bool { return cmp.Equal(updated, c.Get("team-a")) })

	events.Delete(storageConfigMap("team-a", updated))
	eventually(t, "the deleted ConfigMap to go away", func() bool { return c.Get("team-a") == nil })
}

func TestNamespaceCache_KeepsTryingWhenForbidden(t *testing.T) {
	want := map[string]string{"enabled": "true"}
	kubeClient := fake.NewSimpleClientset(storageConfigMap("team-a", want))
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

	c := artifactconfig.NewNamespaceCache(kubeClient)
	c.Start(t.Context())
	if waitForSync(t, c, 200*time.Millisecond) {
		t.Fatal("WaitForSync = true while list and watch are forbidden")
	}
	if got := c.Get("team-a"); got != nil {
		t.Errorf("Get before the cache is in sync = %v, want nil", got)
	}

	// Once the requests are allowed, the cache fills without being restarted.
	forbidden.Store(false)
	if !waitForSync(t, c, waitTimeout) {
		t.Fatalf("the cache did not sync within %s after list and watch were allowed", waitTimeout)
	}
	if d := cmp.Diff(want, c.Get("team-a")); d != "" {
		t.Errorf("Get after the cache synced (-want +got):\n%s", d)
	}
}
