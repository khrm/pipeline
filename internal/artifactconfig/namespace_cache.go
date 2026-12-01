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

// Package artifactconfig keeps a local copy of the namespace-level artifact
// storage ConfigMaps, so that readers do not have to call the API server.
package artifactconfig

import (
	"context"
	"maps"

	"github.com/tektoncd/pipeline/pkg/apis/config"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	corev1informers "k8s.io/client-go/informers/core/v1"
	"k8s.io/client-go/kubernetes"
	corev1listers "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
)

// NamespaceCache holds the artifact storage ConfigMap of every namespace that
// has one. It is empty until Start is called. From then on a watch keeps it up
// to date.
type NamespaceCache struct {
	informer cache.SharedIndexInformer
	lister   corev1listers.ConfigMapLister
}

// NewNamespaceCache returns a cache for the ConfigMaps named
// config.ArtifactStorageConfigName in all namespaces. It makes no request
// until Start is called.
//
// The list and watch requests carry a metadata.name field selector. The API
// server then sends only the ConfigMaps with that name, and the RBAC rule of
// the caller can be limited to that resourceName with the verbs list and watch.
func NewNamespaceCache(kubeClient kubernetes.Interface) *NamespaceCache {
	selector := fields.OneTermEqualSelector(metav1.ObjectNameField, config.ArtifactStorageConfigName).String()
	informer := corev1informers.NewFilteredConfigMapInformer(kubeClient, metav1.NamespaceAll, 0,
		cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc},
		func(options *metav1.ListOptions) {
			options.FieldSelector = selector
		})
	return &NamespaceCache{
		informer: informer,
		lister:   corev1listers.NewConfigMapLister(informer.GetIndexer()),
	}
}

// Start starts the watch that fills the cache and keeps it up to date. It
// returns without waiting for the cache to fill. The watch runs until ctx is
// done. Start must not be called more than once.
func (c *NamespaceCache) Start(ctx context.Context) {
	go c.informer.RunWithContext(ctx)
}

// WaitForSync blocks until the cache has loaded the ConfigMaps for the first
// time or ctx is done, and reports whether the cache is in sync. The watch
// keeps retrying after a failure, so a cache that is not in sync can still
// get there later.
func (c *NamespaceCache) WaitForSync(ctx context.Context) bool {
	return cache.WaitForCacheSync(ctx.Done(), c.informer.HasSynced)
}

// Get returns a copy of the data of the artifact storage ConfigMap in
// namespace. It returns nil when the namespace has none, and also while the
// cache is not in sync. It never calls the API server.
func (c *NamespaceCache) Get(namespace string) map[string]string {
	cm, err := c.lister.ConfigMaps(namespace).Get(config.ArtifactStorageConfigName)
	if err != nil {
		return nil
	}
	return maps.Clone(cm.Data)
}
