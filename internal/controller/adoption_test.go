package controller

import (
	"context"
	"fmt"
	"testing"

	api "github.com/apeirora/showroom-msp-apeiro-hosting/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const (
	str_adoption_test_tenantSlashTestStr = "tenant/test"
)
const (
	str_adoption_test_statusKey = "status"
)
const str_adoption_test_tenantStr = "tenant"
const str_adoption_test_legacyStr = "legacy"
const (
	str_adoption_test_ironCoreShootKind  = "IronCoreShoot"
	str_adoption_test_openStackShootKind = "OpenStackShoot"
	str_adoption_test_alreadyAdoptedStr  = "already-adopted"
	str_adoption_test_annotationsKey     = "annotations"
	str_adoption_test_apiVersionKey      = "apiVersion"
	str_adoption_test_configStr          = "config"
	str_adoption_test_gardenStr          = "garden"
	str_adoption_test_metadataKey        = "metadata"
	str_adoption_test_nameKey            = "name"
	str_adoption_test_namespaceKey       = "namespace"
	str_adoption_test_shootUIDStr        = "shoot-uid"
	str_adoption_test_testStr            = "test"
)

type adoptionGardener struct {
	*fakeGardener
	creates, deletes, adopts int
	failAdopt                bool
}

func (g *adoptionGardener) CreateShoot(ctx context.Context, shoot *unstructured.Unstructured) error {
	g.creates++
	return g.fakeGardener.CreateShoot(ctx, shoot)
}
func (g *adoptionGardener) DeleteShoot(ctx context.Context, name string) (bool, error) {
	g.deletes++
	return g.fakeGardener.DeleteShoot(ctx, name)
}
func (g *adoptionGardener) AdoptShoot(_ context.Context, live *unstructured.Unstructured, owner string) error {
	g.adopts++
	if g.failAdopt {
		return fmt.Errorf("adoption conflict")
	}
	annotations := live.GetAnnotations()
	annotations[shootOwnerAnnotation] = owner
	delete(annotations, legacyShootOwnerAnnotation)
	live.SetAnnotations(annotations)
	return nil
}

func TestAdoptionThroughReconcileNeverCreatesOrDeletes(t *testing.T) {
	for _, kind := range []string{str_adoption_test_ironCoreShootKind, str_adoption_test_openStackShootKind} {
		for _, scenario := range []string{str_adoption_test_legacyStr, str_adoption_test_alreadyAdoptedStr, "absent", "uid-mismatch", "namespace-mismatch", "name-mismatch", "deleting", "foreign-legacy-owner", "foreign-new-owner", "missing-owner", "patch-conflict"} {
			t.Run(kind+"/"+scenario, func(t *testing.T) {
				scheme := runtime.NewScheme()
				if err := corev1.AddToScheme(scheme); err != nil {
					t.Fatal(err)
				}
				if err := api.AddToScheme(scheme); err != nil {
					t.Fatal(err)
				}
				scheme.AddKnownTypeWithName(scpcGVK, &unstructured.Unstructured{})
				meta := metav1.ObjectMeta{Name: str_adoption_test_testStr, Namespace: str_adoption_test_tenantStr, UID: "new-cr", Annotations: map[string]string{AdoptShootUIDAnnotation: str_adoption_test_shootUIDStr}}
				newShoot := func() FlavorShoot {
					if kind == str_adoption_test_openStackShootKind {
						return &api.OpenStackShoot{}
					}
					return &api.IronCoreShoot{}
				}
				sh := newShoot()
				sh.SetName(meta.Name)
				sh.SetNamespace(meta.Namespace)
				sh.SetUID(meta.UID)
				sh.SetAnnotations(meta.Annotations)
				secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: str_adoption_test_gardenStr, Namespace: str_adoption_test_tenantStr}, Data: map[string][]byte{kubeconfigKey: []byte(str_adoption_test_configStr)}}
				c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(sh).WithObjects(sh, secret).Build()
				g := &adoptionGardener{fakeGardener: newFakeGardener()}
				name := gardenShootName(kind, sh.GetNamespace(), sh.GetName())
				live := &unstructured.Unstructured{Object: map[string]any{str_adoption_test_apiVersionKey: "core.gardener.cloud/v1beta1", "kind": "Shoot", str_adoption_test_metadataKey: map[string]any{str_adoption_test_nameKey: name, str_adoption_test_namespaceKey: testGardenNamespace, "uid": str_adoption_test_shootUIDStr, "resourceVersion": "1", str_adoption_test_annotationsKey: map[string]any{legacyShootOwnerAnnotation: str_adoption_test_tenantSlashTestStr}}, str_adoption_test_statusKey: map[string]any{"lastOperation": map[string]any{"state": "Succeeded"}}}}
				switch scenario {
				case str_adoption_test_alreadyAdoptedStr:
					live.SetAnnotations(map[string]string{shootOwnerAnnotation: str_adoption_test_tenantSlashTestStr})
				case "uid-mismatch":
					live.SetUID("replacement")
				case "namespace-mismatch":
					live.SetNamespace("foreign")
				case "name-mismatch":
					live.SetName("foreign")
				case "deleting":
					now := metav1.Now()
					live.SetDeletionTimestamp(&now)
				case "foreign-legacy-owner":
					live.SetAnnotations(map[string]string{legacyShootOwnerAnnotation: "other/cr"})
				case "foreign-new-owner":
					live.SetAnnotations(map[string]string{legacyShootOwnerAnnotation: str_adoption_test_tenantSlashTestStr, shootOwnerAnnotation: "other/cr"})
				case "missing-owner":
					live.SetAnnotations(nil)
				case "patch-conflict":
					g.failAdopt = true
				}
				if scenario != "absent" {
					g.shoots[name] = live
				}
				r := &ShootReconciler{Client: c, Scheme: scheme, KindName: kind, SCPCName: str_adoption_test_configStr, New: newShoot, KubeconfigSource: KubeconfigSourceGlobal, GlobalKubeconfigSecretName: str_adoption_test_gardenStr, GlobalKubeconfigSecretNamespace: str_adoption_test_tenantStr, NewGardener: func([]byte, string) (Gardener, error) { return g, nil }, defaults: &flavorDefaults{targetNamespace: testGardenNamespace}}
				success := scenario == str_adoption_test_legacyStr || scenario == str_adoption_test_alreadyAdoptedStr
				for i := 0; i < 2; i++ {
					_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(sh)})
					if (err == nil) != success {
						t.Fatalf("success=%v, err=%v", success, err)
					}
				}
				if g.creates != 0 || g.deletes != 0 {
					t.Fatalf("creates=%d deletes=%d", g.creates, g.deletes)
				}
				if success {
					if string(live.GetUID()) != str_adoption_test_shootUIDStr || live.GetAnnotations()[shootOwnerAnnotation] != str_adoption_test_tenantSlashTestStr || live.GetAnnotations()[legacyShootOwnerAnnotation] != "" {
						t.Fatal("Shoot identity or owner differs")
					}
					if err := c.Get(context.Background(), client.ObjectKeyFromObject(sh), sh); err != nil {
						t.Fatal(err)
					}
					if sh.GetShootStatus().Phase != phaseReady || sh.GetShootStatus().KubeconfigSecretRef == nil {
						t.Fatalf("adopted CR not ready: %+v", sh.GetShootStatus())
					}
					if scenario == str_adoption_test_legacyStr && g.adopts != 1 {
						t.Fatalf("adoption count=%d", g.adopts)
					}
				}
			})
		}
	}
}
