package controller

import (
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const (
	str_account_scpc_test_apiVersionKey = "apiVersion"
	str_account_scpc_test_namespaceKey  = "namespace"
)

func TestAccountSCPCRendering(t *testing.T) {
	for _, f := range flavors {
		scpc, err := renderSCPC(f, "account")
		if err != nil {
			t.Fatal(err)
		}
		for _, field := range []string{str_account_scpc_test_namespaceKey, "kubeconfigSecretRef", "kcpAccount"} {
			if _, found, _ := unstructured.NestedFieldNoCopy(scpc.Object, "spec", "target", field); found {
				t.Fatalf("%s has destination selector %s", f.scpcName, field)
			}
		}
		secretNS, _, _ := unstructured.NestedString(scpc.Object, "spec", "kubeconfigSource", "secretRef", str_account_scpc_test_namespaceKey)
		if secretNS != "default" {
			t.Fatal("exported kubeconfig Secret is not in the account default namespace")
		}
		resources, _, _ := unstructured.NestedSlice(scpc.Object, "spec", "resources")
		if resources[0].(map[string]any)[str_account_scpc_test_apiVersionKey] != "apeiro.eu/v1alpha1" {
			t.Fatal("wrong child group")
		}
	}
}
