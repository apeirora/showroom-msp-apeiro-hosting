package controller

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"

	apeirov1alpha1 "github.com/apeirora/showroom-msp-apeiro-hosting/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"
)

const (
	str_ironcore_config_test_ironCoreShootKind = "IronCoreShoot"
	str_ironcore_config_test_maximumStr        = "maximum"
	str_ironcore_config_test_nameKey           = "name"
	str_ironcore_config_test_namespaceKey      = "namespace"
	str_ironcore_config_test_testStr           = "test"
	str_ironcore_config_test_typeKey           = "type"
	str_ironcore_config_test_wdf4aStr          = "wdf4a"
	str_ironcore_config_test_wdf4bStr          = "wdf4b"
	str_ironcore_config_test_wdf4cStr          = "wdf4c"
)

func gardenDevConfig(t interface {
	Helper()
	Fatal(...interface{})
}) []byte {
	t.Helper()
	data, err := os.ReadFile("../../charts/apeiroprovider-operator/examples/garden-dev.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var values struct {
		SCPC struct {
			IronCore IronCoreConfig `json:"ironcore"`
		} `json:"scpc"`
	}
	if err := yaml.Unmarshal(data, &values); err != nil {
		t.Fatal(err)
	}
	data, err = yaml.Marshal(values.SCPC.IronCore)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestIronCoreConfigurationRequired(t *testing.T) {
	if _, err := ConfigureIronCoreManifest([]byte("{}")); err == nil || !strings.Contains(err.Error(), "projectNamespace") {
		t.Fatalf("expected project error, got %v", err)
	}
	if _, err := parseFlavorDefaults(ironcoreSCPCManifest); err == nil {
		t.Fatal("unconfigured skeleton must not have landscape defaults")
	}
	for _, old := range []string{"garden-pm-cc-d2", "wdf4-ora-dev", "1.34.5", "10Gi"} {
		if strings.Contains(string(ironcoreSCPCManifest), old) {
			t.Fatalf("old default remains: %s", old)
		}
	}
}

func TestIronCoreConfigurationMissingFields(t *testing.T) {
	for _, path := range [][]string{{"cloudProfile", str_ironcore_config_test_nameKey}, {"credentialsBindingName"}, {"kubernetes", "version"}, {"region"}, {"networking", "pods"}} {
		t.Run(strings.Join(path, "."), func(t *testing.T) {
			var config IronCoreConfig
			if err := yaml.Unmarshal(gardenDevConfig(t), &config); err != nil {
				t.Fatal(err)
			}
			unstructured.RemoveNestedField(config.ShootSpec, path...)
			data, err := yaml.Marshal(config)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := ConfigureIronCoreManifest(data); err == nil || !strings.Contains(err.Error(), strings.Join(path, ".")) {
				t.Fatalf("expected missing field error, got %v", err)
			}
		})
	}
}

func checkGardenDevManifest(t *testing.T, data []byte) {
	t.Helper()
	manifest, err := ConfigureIronCoreManifest(data)
	if err != nil {
		t.Fatal(err)
	}
	defaults, err := parseFlavorDefaults(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if defaults.targetNamespace != testGardenNamespace {
		t.Fatal(defaults.targetNamespace)
	}
	shoot, err := renderDefaultShootManifest(defaults, "account", "shoot")
	if err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{"spec.cloudProfile.name": "ironcore", "spec.credentialsBindingName": "ironcore-infra", "spec.kubernetes.version": "1.33.13", "spec.region": "wdf4", "spec.networking.type": "calico", "spec.dns.domain": "shoot.account.dev.ic.showroom.apeirora.eu"} {
		got, _, err := unstructured.NestedString(shoot.Object, strings.Split(path, ".")...)
		if err != nil || got != want {
			t.Fatalf("%s: got %q, want %q (%v)", path, got, want, err)
		}
	}
	workers, _, _ := unstructured.NestedSlice(shoot.Object, "spec", "provider", "workers")
	worker := workers[0].(map[string]interface{})
	if shoot.GetAnnotations()["authentication.gardener.cloud/issuer"] != "managed" {
		t.Fatal("managed issuer annotation lost")
	}
	extensions, _, _ := unstructured.NestedSlice(shoot.Object, "spec", "extensions")
	if len(extensions) != 2 {
		t.Fatal("DNS/certificate extensions lost")
	}
	providers, _, _ := unstructured.NestedSlice(shoot.Object, "spec", "dns", "providers")
	if len(providers) != 1 || providers[0].(map[string]interface{})[str_ironcore_config_test_typeKey] != "openstack-designate" {
		t.Fatal("DNS provider lost")
	}
	for _, key := range []string{"minimum", str_ironcore_config_test_maximumStr} {
		got, _, err := unstructured.NestedInt64(worker, key)
		if err != nil || got != 1 {
			t.Fatalf("%s must be integer 1: %v (%v)", key, worker[key], err)
		}
	}
	machine, _, _ := unstructured.NestedString(worker, "machine", str_ironcore_config_test_typeKey)
	if machine != "memory-intel1-1cpu" {
		t.Fatal(machine)
	}
	volume, _, _ := unstructured.NestedString(worker, "volume", "size")
	if volume != "50Gi" {
		t.Fatal(volume)
	}
	zones, _, _ := unstructured.NestedStringSlice(worker, "zones")
	if len(zones) != 1 || zones[0] != str_ironcore_config_test_wdf4aStr {
		t.Fatal(zones)
	}
	scpc, err := renderSCPC(flavor{scpcName: ironcoreSCPCName, manifest: manifest}, "account")
	if err != nil {
		t.Fatal(err)
	}
	target, _, _ := unstructured.NestedString(scpc.Object, "spec", "target", str_ironcore_config_test_namespaceKey)
	if target != "" {
		t.Fatal(target)
	}
	resources, _, _ := unstructured.NestedSlice(scpc.Object, "spec", "resources")
	if resources[0].(map[string]interface{})["template"] != defaults.template {
		t.Fatal("namespace and standalone callers use different templates")
	}
}

func TestGardenDevConfiguration(t *testing.T) { checkGardenDevManifest(t, gardenDevConfig(t)) }

func TestIronCoreZonesFollowWorkerMaximum(t *testing.T) {
	manifest, err := ConfigureIronCoreManifest(gardenDevConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	defaults, err := parseFlavorDefaults(manifest)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		maxNodes int
		want     []string
	}{
		{1, []string{str_ironcore_config_test_wdf4aStr}},
		{2, []string{str_ironcore_config_test_wdf4aStr, str_ironcore_config_test_wdf4bStr}},
		{3, []string{str_ironcore_config_test_wdf4aStr, str_ironcore_config_test_wdf4bStr, str_ironcore_config_test_wdf4cStr}},
		{4, []string{str_ironcore_config_test_wdf4aStr, str_ironcore_config_test_wdf4bStr, str_ironcore_config_test_wdf4cStr}},
	} {
		shoot, err := renderShootManifest(defaults, "account", "shoot", 1, tc.maxNodes)
		if err != nil {
			t.Fatal(err)
		}
		workers, _, _ := unstructured.NestedSlice(shoot.Object, "spec", "provider", "workers")
		worker := workers[0].(map[string]interface{})
		zones, _, _ := unstructured.NestedStringSlice(worker, "zones")
		if strings.Join(zones, ",") != strings.Join(tc.want, ",") {
			t.Fatalf("maximum %d: zones %v, want %v", tc.maxNodes, zones, tc.want)
		}
		maximum, _, _ := unstructured.NestedInt64(worker, str_ironcore_config_test_maximumStr)
		if maximum < int64(len(zones)) {
			t.Fatalf("maximum %d is lower than zone count %d", maximum, len(zones))
		}
	}
}

func TestIronCoreChartRender(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm is required for chart render tests")
	}
	chart := "../../charts/apeiroprovider-operator"
	output, err := exec.Command("helm", "template", str_ironcore_config_test_testStr, chart).CombinedOutput()
	if err == nil || !strings.Contains(string(output), "scpc.ironcore.projectNamespace is required") {
		t.Fatalf("default values must fail: %s (%v)", output, err)
	}
	output, err = exec.Command("helm", "template", str_ironcore_config_test_testStr, chart, "-f", chart+"/examples/garden-dev.yaml").CombinedOutput()
	if err != nil {
		t.Fatalf("%s: %v", output, err)
	}
	var configData string
	for _, doc := range strings.Split(string(output), "\n---") {
		var obj map[string]interface{}
		if err := yaml.Unmarshal([]byte(doc), &obj); err != nil {
			t.Fatal(err)
		}
		if obj["kind"] == "ConfigMap" {
			configData, _, _ = unstructured.NestedString(obj, "data", "ironcore.yaml")
		}
		if obj["kind"] == "Deployment" {
			raw := string(output)
			for _, value := range []string{"--ironcore-config=/etc/apeiro-provider/ironcore.yaml", "checksum/ironcore-config:", "mountPath: /etc/apeiro-provider", "name: apeiro-provider-ironcore-config"} {
				if !strings.Contains(raw, value) {
					t.Fatalf("missing config connection: %s", value)
				}
			}
		}
	}
	if configData == "" {
		t.Fatal("chart has no IronCore config")
	}
	checkGardenDevManifest(t, []byte(configData))
}

func TestIronCoreExplicitMachineAndExtraSettings(t *testing.T) {
	var config IronCoreConfig
	if err := yaml.Unmarshal(gardenDevConfig(t), &config); err != nil {
		t.Fatal(err)
	}
	config.Profiles = nil
	autoscaling := false
	config.Autoscaling = &autoscaling
	workers, _, _ := unstructured.NestedSlice(config.ShootSpec, "provider", "workers")
	worker := workers[0].(map[string]interface{})
	if err := unstructured.SetNestedField(worker, "memory-intel1-8cpu", "machine", str_ironcore_config_test_typeKey); err != nil {
		t.Fatal(err)
	}
	if err := unstructured.SetNestedField(worker, "100Gi", "volume", "size"); err != nil {
		t.Fatal(err)
	}
	if err := unstructured.SetNestedStringSlice(worker, []string{str_ironcore_config_test_wdf4cStr}, "zones"); err != nil {
		t.Fatal(err)
	}
	if err := unstructured.SetNestedSlice(config.ShootSpec, []interface{}{worker}, "provider", "workers"); err != nil {
		t.Fatal(err)
	}
	config.ShootSpec["purpose"] = "evaluation"
	config.ShootAnnotations = nil
	if err := unstructured.SetNestedField(config.ShootSpec, "https://issuer.example.test", "kubernetes", "kubeAPIServer", "serviceAccountConfig", "issuer"); err != nil {
		t.Fatal(err)
	}
	if err := unstructured.SetNestedStringSlice(config.ShootSpec, []string{"https://old-issuer.example.test"}, "kubernetes", "kubeAPIServer", "serviceAccountConfig", "acceptedIssuers"); err != nil {
		t.Fatal(err)
	}
	config.ShootSpec["extensions"] = []interface{}{map[string]interface{}{str_ironcore_config_test_typeKey: "shoot-cert-service"}}
	if err := unstructured.SetNestedField(config.ShootSpec, "10.0.0.0/16", "networking", "nodes"); err != nil {
		t.Fatal(err)
	}
	if err := unstructured.SetNestedField(config.ShootSpec, false, "networking", "providerConfig", "vxlan", "enabled"); err != nil {
		t.Fatal(err)
	}
	data, err := yaml.Marshal(config)
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := ConfigureIronCoreManifest(data)
	if err != nil {
		t.Fatal(err)
	}
	defaults, err := parseFlavorDefaults(manifest)
	if err != nil {
		t.Fatal(err)
	}
	shoot, err := renderDefaultShootManifest(defaults, "account", str_ironcore_config_test_testStr)
	if err != nil {
		t.Fatal(err)
	}
	workers, _, _ = unstructured.NestedSlice(shoot.Object, "spec", "provider", "workers")
	worker = workers[0].(map[string]interface{})
	for path, want := range map[string]string{"machine.type": "memory-intel1-8cpu", "volume.size": "100Gi"} {
		got, _, err := unstructured.NestedString(worker, strings.Split(path, ".")...)
		if err != nil || got != want {
			t.Fatalf("%s = %q (%v)", path, got, err)
		}
	}
	scpc, err := renderSCPC(flavor{scpcName: ironcoreSCPCName, manifest: manifest}, "account")
	if err != nil {
		t.Fatal(err)
	}
	autoscale, found, err := unstructured.NestedBool(scpc.Object, "spec", "autoscaling")
	if err != nil || !found || autoscale {
		t.Fatalf("autoscaling override lost: %v %v %v", autoscale, found, err)
	}
	checkIssuerFields(t, shoot)
	purpose, _, _ := unstructured.NestedString(shoot.Object, "spec", "purpose")
	if purpose != "evaluation" {
		t.Fatal(purpose)
	}
	nodes, _, _ := unstructured.NestedString(shoot.Object, "spec", "networking", "nodes")
	if nodes != "10.0.0.0/16" {
		t.Fatal(nodes)
	}
	vxlan, found, err := unstructured.NestedBool(shoot.Object, "spec", "networking", "providerConfig", "vxlan", "enabled")
	if err != nil || !found || vxlan {
		t.Fatalf("vxlan override lost: %v %v %v", vxlan, found, err)
	}
	zones, _, _ := unstructured.NestedStringSlice(worker, "zones")
	if len(zones) != 1 || zones[0] != str_ironcore_config_test_wdf4cStr {
		t.Fatal(zones)
	}
	checkSingleZoneWorkerCounts(t, worker, len(zones))
	extensions, _, _ := unstructured.NestedSlice(shoot.Object, "spec", "extensions")
	if len(extensions) != 1 {
		t.Fatal(extensions)
	}
}

func checkIssuerFields(t *testing.T, shoot *unstructured.Unstructured) {
	t.Helper()
	issuer, _, _ := unstructured.NestedString(shoot.Object, "spec", "kubernetes", "kubeAPIServer", "serviceAccountConfig", "issuer")
	if issuer != "https://issuer.example.test" {
		t.Fatal("service-account issuer lost")
	}
	accepted, _, _ := unstructured.NestedStringSlice(shoot.Object, "spec", "kubernetes", "kubeAPIServer", "serviceAccountConfig", "acceptedIssuers")
	if len(accepted) != 1 || accepted[0] != "https://old-issuer.example.test" {
		t.Fatal("accepted issuers lost")
	}
}

func TestIronCoreShootCallerKeepsManagedIssuer(t *testing.T) {
	manifest, err := ConfigureIronCoreManifest(gardenDevConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	defaults, err := parseFlavorDefaults(manifest)
	if err != nil {
		t.Fatal(err)
	}
	r := &ShootReconciler{defaults: defaults}
	sh := &apeirov1alpha1.IronCoreShoot{ObjectMeta: metav1.ObjectMeta{Name: "sc-demo", Namespace: "account"}}
	name := gardenShootName(str_ironcore_config_test_ironCoreShootKind, sh.Namespace, sh.Name)
	garden := newFakeGardener()
	if err := r.createShoot(context.Background(), garden, sh, name); err != nil {
		t.Fatal(err)
	}
	created := garden.shoots[name]
	if created.GetName() != name || created.GetNamespace() != testGardenNamespace {
		t.Fatal("configured Garden target lost")
	}
	for key, want := range map[string]string{shootOwnerAnnotation: "account/sc-demo", "authentication.gardener.cloud/issuer": "managed"} {
		if created.GetAnnotations()[key] != want {
			t.Fatalf("%s annotation lost", key)
		}
	}
	domain, _, _ := unstructured.NestedString(created.Object, "spec", "dns", "domain")
	if domain != "sc-demo.account.dev.ic.showroom.apeirora.eu" {
		t.Fatal(domain)
	}
}

func checkSingleZoneWorkerCounts(t *testing.T, worker map[string]interface{}, zoneCount int) {
	t.Helper()
	for _, key := range []string{"minimum", str_ironcore_config_test_maximumStr} {
		count, found, err := unstructured.NestedInt64(worker, key)
		if err != nil || !found || count != 1 {
			t.Fatalf("single-zone %s must preserve one requested worker: %v (%v)", key, worker[key], err)
		}
		if key == str_ironcore_config_test_maximumStr && count < int64(zoneCount) {
			t.Fatal("single-zone Shoot violates Gardener's maximum >= zone count rule")
		}
	}
}
