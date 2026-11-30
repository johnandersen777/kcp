/*
Copyright 2026 The kcp Authors.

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

package crdestablish

import (
	"time"

	apiextensionshelpers "k8s.io/apiextensions-apiserver/pkg/apihelpers"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apiextensions-apiserver/pkg/controller/establish"
	genericapiserver "k8s.io/apiserver/pkg/server"
	"k8s.io/client-go/tools/cache"

	kcpapiextensionsv1client "github.com/kcp-dev/client-go/apiextensions/client/typed/apiextensions/v1"
	kcpapiextensionsv1informers "github.com/kcp-dev/client-go/apiextensions/informers/apiextensions/v1"
	"github.com/kcp-dev/logicalcluster/v3"
)

const hookName = "kcp-establish-added-crds"

// Install runs an establishing controller that gets every CRD the informer adds with its names accepted and not
// Established, with the delay the apiextensions CRD handler uses when an update brings such a CRD. The handler queues
// only on update, and a server stopped between a CRD's NamesAccepted and Established writes adds that CRD on every
// later start, where the naming controller writes nothing more.
func Install(server *genericapiserver.GenericAPIServer, crdInformer kcpapiextensionsv1informers.CustomResourceDefinitionClusterInformer, crdClient kcpapiextensionsv1client.CustomResourceDefinitionsClusterGetter, masterCount int) error {
	delay := time.Duration(0)
	if masterCount > 1 {
		delay = 5 * time.Second
	}
	controller, err := newController(crdInformer, crdClient, delay)
	if err != nil {
		return err
	}
	return server.AddPostStartHook(hookName, func(hookContext genericapiserver.PostStartHookContext) error {
		go controller.RunWithContext(hookContext)
		return nil
	})
}

func newController(crdInformer kcpapiextensionsv1informers.CustomResourceDefinitionClusterInformer, crdClient kcpapiextensionsv1client.CustomResourceDefinitionsClusterGetter, delay time.Duration) (*establish.EstablishingController, error) {
	controller := establish.NewEstablishingController(crdInformer, crdClient)
	if _, err := crdInformer.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj interface{}) {
			crd, ok := obj.(*apiextensionsv1.CustomResourceDefinition)
			if !ok {
				return
			}
			if apiextensionshelpers.IsCRDConditionTrue(crd, apiextensionsv1.NamesAccepted) &&
				!apiextensionshelpers.IsCRDConditionTrue(crd, apiextensionsv1.Established) {
				controller.QueueCRD(crd.Name, logicalcluster.From(crd), delay)
			}
		},
	}); err != nil {
		return nil, err
	}
	return controller, nil
}
