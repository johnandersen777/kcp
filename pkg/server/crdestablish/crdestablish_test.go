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
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	apiextensionshelpers "k8s.io/apiextensions-apiserver/pkg/apihelpers"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apiextensions-apiserver/pkg/controller/establish"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	kcpapiextensionsfake "github.com/kcp-dev/client-go/apiextensions/client/fake"
	kcpapiextensionsinformers "github.com/kcp-dev/client-go/apiextensions/informers"
	"github.com/kcp-dev/logicalcluster/v3"
)

var boundCRDs = logicalcluster.Name("system:bound-crds")

func crd(name string, conditions ...apiextensionsv1.CustomResourceDefinitionCondition) *apiextensionsv1.CustomResourceDefinition {
	return &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Annotations: map[string]string{logicalcluster.AnnotationKey: boundCRDs.String()},
		},
		Status: apiextensionsv1.CustomResourceDefinitionStatus{Conditions: conditions},
	}
}

func installing(name string) *apiextensionsv1.CustomResourceDefinition {
	return crd(name,
		apiextensionsv1.CustomResourceDefinitionCondition{Type: apiextensionsv1.NamesAccepted, Status: apiextensionsv1.ConditionTrue, Reason: "NoConflicts"},
		apiextensionsv1.CustomResourceDefinitionCondition{Type: apiextensionsv1.Established, Status: apiextensionsv1.ConditionFalse, Reason: "Installing"},
	)
}

func established(t *testing.T, client *kcpapiextensionsfake.ClusterClientset, name string) bool {
	t.Helper()
	got, err := client.Cluster(boundCRDs.Path()).ApiextensionsV1().CustomResourceDefinitions().Get(context.Background(), name, metav1.GetOptions{})
	require.NoError(t, err)
	return apiextensionshelpers.IsCRDConditionTrue(got, apiextensionsv1.Established)
}

func run(t *testing.T, withAddHandler bool, crds ...*apiextensionsv1.CustomResourceDefinition) *kcpapiextensionsfake.ClusterClientset {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	objects := make([]runtime.Object, 0, len(crds))
	for _, c := range crds {
		objects = append(objects, c)
	}
	client := kcpapiextensionsfake.NewSimpleClientset(objects...)
	factory := kcpapiextensionsinformers.NewSharedInformerFactory(client, 0)
	crdInformer := factory.Apiextensions().V1().CustomResourceDefinitions()

	var controller *establish.EstablishingController
	if withAddHandler {
		var err error
		controller, err = newController(crdInformer, client.ApiextensionsV1(), 0)
		require.NoError(t, err)
	} else {
		controller = establish.NewEstablishingController(crdInformer, client.ApiextensionsV1())
	}
	factory.Start(ctx.Done())
	factory.WaitForCacheSync(ctx.Done())
	go controller.RunWithContext(ctx)
	return client
}

func TestAddedCRDInstallingGetsEstablished(t *testing.T) {
	client := run(t, true, installing("computecontracts.example.io"), crd("unnamed.example.io"))

	require.Eventually(t, func() bool {
		return established(t, client, "computecontracts.example.io")
	}, 10*time.Second, 50*time.Millisecond, "an added CRD with its names accepted was not Established")
	require.False(t, established(t, client, "unnamed.example.io"), "an added CRD without accepted names was Established")
}

func TestAddedCRDInstallingStaysWithoutAddHandler(t *testing.T) {
	client := run(t, false, installing("computecontracts.example.io"))

	time.Sleep(2 * time.Second)
	require.False(t, established(t, client, "computecontracts.example.io"), "the establishing controller alone got an added CRD")
}
