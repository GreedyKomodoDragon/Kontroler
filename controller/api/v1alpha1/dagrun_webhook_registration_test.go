/*
Copyright 2024.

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

package v1alpha1

import (
	"net/http"
	"net/url"
	"testing"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
)

type webhookTestManager struct {
	ctrl.Manager
	scheme *runtime.Scheme
	server webhook.Server
}

func (m webhookTestManager) GetConfig() *rest.Config          { return &rest.Config{} }
func (m webhookTestManager) GetScheme() *runtime.Scheme       { return m.scheme }
func (m webhookTestManager) GetWebhookServer() webhook.Server { return m.server }

func TestSetupWebhookWithManagerRegistersRoutes(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	server := webhook.NewServer(webhook.Options{})
	manager := webhookTestManager{scheme: scheme, server: server}

	if err := (&DagRun{}).SetupWebhookWithManager(manager); err != nil {
		t.Fatal(err)
	}

	for _, path := range []string{
		"/mutate-kontroler-greedykomodo-v1alpha1-dagrun",
		"/validate-kontroler-greedykomodo-v1alpha1-dagrun",
	} {
		_, pattern := server.WebhookMux().Handler(&http.Request{URL: &url.URL{Path: path}})
		if pattern != path {
			t.Errorf("webhook path %q is not registered", path)
		}
	}
}
