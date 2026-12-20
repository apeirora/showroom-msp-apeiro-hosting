/*
Copyright 2026.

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

package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	apeirov1alpha1 "github.com/apeirora/showroom-msp-apeiro-hosting/api/v1alpha1"
	"github.com/apeirora/showroom-msp-apeiro-hosting/internal/secretpolicy"
)

const (
	str_shoot_controller_apiVersionKey = "apiVersion"
	str_shoot_controller_nameKey       = "name"
	str_shoot_controller_namespaceKey  = "namespace"
	str_shoot_controller_trueStr       = "true"
)
const (
	shootFinalizer = "apeiro.eu/provider"

	conditionReady = "Ready"

	providerRequeue     = 5 * time.Minute
	provisioningRequeue = 30 * time.Second

	// kubeconfigKey is the Secret data key holding the admin kubeconfig,
	// matching the simple-cluster convention.
	kubeconfigKey = "kubeconfig"

	phasePending      = "Pending"
	phaseProvisioning = "Provisioning"
	phaseReady        = "Ready"
	phaseFailed       = "Failed"
	phaseDeleting     = "Deleting"
)

// FlavorShoot is the common surface both Apeiro Integration provider CRs
// (OpenStackShoot, IronCoreShoot) present to the generic reconciler.
type FlavorShoot interface {
	client.Object
	GetSpecText() string
	GetShootStatus() *apeirov1alpha1.ShootStatus
}

// ShootReconciler manages one flavor's provider CR as a standalone cluster
// service: each CR provisions a real Gardener Shoot on the provider's Gardener
// (spec is the Shoot manifest; when empty the flavor's embedded default
// template is used), mirrors the Shoot's lifecycle into status and maintains
// an admin-kubeconfig Secret next to the CR. The flavor's SCPC is still
// created by the NamespaceReconciler on bind and is reported via
// status.providerConfigs, but the CR no longer influences it.
type ShootReconciler struct {
	client.Client
	SecretPolicy secretpolicy.Policy
	Scheme       *runtime.Scheme
	// SCPCName is the SimpleClusterProviderConfig this flavor materialises.
	SCPCName string
	// KindName is the flavor CR Kind, part of the Gardener Shoot name hash.
	KindName string
	// Manifest is the flavor's embedded SCPC skeleton; the Shoot defaults
	// (garden namespace, template, input defaults) are parsed from it.
	Manifest []byte
	// New returns a fresh empty CR of the flavor's Kind.
	New func() FlavorShoot
	// ControllerName names the controller (and its For() resource).
	ControllerName string

	// KubeconfigSource and the secret coordinates locate the Gardener admin
	// kubeconfig, exactly as for the NamespaceReconciler.
	KubeconfigSource                KubeconfigSource
	GlobalKubeconfigSecretName      string
	GlobalKubeconfigSecretNamespace string
	ClientKubeconfigSecretName      string

	// NewGardener builds the Gardener access; tests inject a fake.
	NewGardener GardenerFactory

	defaults *flavorDefaults
}

// +kubebuilder:rbac:groups=apeiro.eu,resources=openstackshoots;ironcoreshoots,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=apeiro.eu,resources=openstackshoots/status;ironcoreshoots/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=apeiro.eu,resources=openstackshoots/finalizers;ironcoreshoots/finalizers,verbs=update
// +kubebuilder:rbac:groups=showroom.apeirora.eu,resources=simpleclusterproviderconfigs,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=showroom.apeirora.eu,resources=simpleclusters,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch;create;update;patch;delete

func (r *ShootReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	sh := r.New()
	if err := r.Get(ctx, req.NamespacedName, sh); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if err := r.validateRawShoot(sh); err != nil {
		return ctrl.Result{RequeueAfter: providerRequeue},
			r.patchStatus(ctx, sh, false, phaseFailed, "ShootCreateFailed", err.Error())
	}

	if !sh.GetDeletionTimestamp().IsZero() {
		return r.reconcileDelete(ctx, sh)
	}

	if !controllerutil.ContainsFinalizer(sh, shootFinalizer) {
		controllerutil.AddFinalizer(sh, shootFinalizer)
		if err := r.Update(ctx, sh); err != nil {
			return ctrl.Result{}, err
		}
	}

	scpcPresent, err := r.scpcExists(ctx, sh.GetNamespace())
	if err != nil {
		return ctrl.Result{}, err
	}

	g, err := r.gardener(ctx, sh.GetNamespace())
	if err != nil {
		return ctrl.Result{RequeueAfter: providerRequeue},
			r.patchStatus(ctx, sh, scpcPresent, phasePending, "GardenerUnavailable", err.Error())
	}

	shootName := gardenShootName(r.KindName, sh.GetNamespace(), sh.GetName())
	live, err := g.GetShoot(ctx, shootName)
	if apierrors.IsNotFound(err) {
		if sh.GetAnnotations()[AdoptShootUIDAnnotation] != "" {
			adoptionErr := fmt.Errorf("adoption requires the existing Gardener Shoot: %w", err)
			return ctrl.Result{}, errors.Join(adoptionErr, r.patchStatus(ctx, sh, scpcPresent, phaseFailed, "ShootAdoptionFailed", adoptionErr.Error()))
		}
		if err := r.createShoot(ctx, g, sh, shootName); err != nil {
			return ctrl.Result{RequeueAfter: providerRequeue},
				r.patchStatus(ctx, sh, scpcPresent, phaseFailed, "ShootCreateFailed", err.Error())
		}
		log.Info("Gardener Shoot created", "shoot", shootName, str_shoot_controller_namespaceKey, sh.GetNamespace(), str_shoot_controller_nameKey, sh.GetName())
		return ctrl.Result{RequeueAfter: provisioningRequeue},
			r.patchStatus(ctx, sh, scpcPresent, phaseProvisioning, "ShootCreated",
				fmt.Sprintf("Gardener Shoot %q created", shootName))
	}
	if err != nil {
		return ctrl.Result{}, err
	}

	if err := r.adoptShoot(ctx, g, sh, live); err != nil {
		return ctrl.Result{}, errors.Join(err, r.patchStatus(ctx, sh, scpcPresent, phaseFailed, "ShootAdoptionFailed", err.Error()))
	}

	phase, message := shootPhase(live)
	if phase == phaseReady {
		if err := r.ensureKubeconfig(ctx, g, sh, shootName); err != nil {
			return ctrl.Result{RequeueAfter: provisioningRequeue},
				r.patchStatus(ctx, sh, scpcPresent, phaseReady, "KubeconfigFailed", err.Error())
		}
		return ctrl.Result{RequeueAfter: providerRequeue},
			r.patchStatus(ctx, sh, scpcPresent, phaseReady, "ShootReady", message)
	}

	reason := "ShootProvisioning"
	if phase == phaseFailed {
		reason = "ShootFailed"
	}
	return ctrl.Result{RequeueAfter: provisioningRequeue},
		r.patchStatus(ctx, sh, scpcPresent, phase, reason, message)
}

// createShoot builds the Shoot manifest and creates it on the Gardener. A
// non-empty CR spec is a plain Gardener Shoot manifest, used verbatim; an empty
// spec falls back to the flavor's embedded default template.
func (r *ShootReconciler) createShoot(ctx context.Context, g Gardener, sh FlavorShoot, shootName string) error {
	text := sh.GetSpecText()
	var shoot *unstructured.Unstructured
	var err error
	if strings.TrimSpace(text) == "" {
		shoot, err = renderDefaultShootManifest(r.defaults, sh.GetNamespace(), sh.GetName())
	} else {
		shoot, err = parseShootManifest(text)
	}
	if err != nil {
		return err
	}
	if strings.TrimSpace(text) != "" {
		if err := r.validateShootReferences(shoot); err != nil {
			return err
		}
	}
	shoot.SetName(shootName)
	shoot.SetNamespace(r.defaults.targetNamespace)
	annotations := shoot.GetAnnotations()
	if annotations == nil {
		annotations = map[string]string{}
	}
	annotations[shootOwnerAnnotation] = sh.GetNamespace() + "/" + sh.GetName()
	shoot.SetAnnotations(annotations)
	return g.CreateShoot(ctx, shoot)
}

// shootPhase maps the Gardener Shoot lastOperation to a CR phase, mirroring
// the SCPC readiness contract (Succeeded -> Ready, Failed/Error -> Failed).
func shootPhase(shoot *unstructured.Unstructured) (string, string) {
	state, _, _ := unstructured.NestedString(shoot.Object, "status", "lastOperation", "state")
	description, _, _ := unstructured.NestedString(shoot.Object, "status", "lastOperation", "description")
	switch state {
	case "":
		return phasePending, "Gardener has not started reconciling the Shoot yet"
	case "Succeeded":
		return phaseReady, "Gardener Shoot is ready"
	case "Failed", "Error":
		if lastErrors, _, _ := unstructured.NestedSlice(shoot.Object, "status", "lastErrors"); len(lastErrors) > 0 {
			if m, ok := lastErrors[0].(map[string]interface{}); ok {
				if d, ok := m["description"].(string); ok && d != "" {
					description = d
				}
			}
		}
		return phaseFailed, description
	default:
		return phaseProvisioning, description
	}
}

// ensureKubeconfig mints (and renews ahead of expiry) the admin kubeconfig for
// the Shoot and stores it in a Secret next to the CR, recorded in status.
func (r *ShootReconciler) ensureKubeconfig(ctx context.Context, g Gardener, sh FlavorShoot, shootName string) error {
	st := sh.GetShootStatus()
	secretName := kubeconfigSecretName(sh.GetName(), r.KindName)

	current := &corev1.Secret{}
	err := r.Get(ctx, types.NamespacedName{Namespace: sh.GetNamespace(), Name: secretName}, current)
	notFound := apierrors.IsNotFound(err)
	if err != nil && !notFound {
		return err
	}
	fresh := notFound ||
		st.KubeconfigExpires == nil ||
		time.Now().Add(kubeconfigRenewalBefore).After(st.KubeconfigExpires.Time)
	if !fresh {
		return nil
	}

	kubeconfig, expires, err := g.AdminKubeconfig(ctx, shootName, kubeconfigValidity)
	if err != nil {
		return err
	}

	if notFound {
		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      secretName,
				Namespace: sh.GetNamespace(),
				Labels:    map[string]string{"apeirora.eu/kubeconfig": str_shoot_controller_trueStr},
			},
			Data: map[string][]byte{kubeconfigKey: kubeconfig},
		}
		if err := controllerutil.SetControllerReference(sh, secret, r.Scheme); err != nil {
			return err
		}
		if err := r.Create(ctx, secret); err != nil {
			return err
		}
	} else {
		current.Data = map[string][]byte{kubeconfigKey: kubeconfig}
		if err := controllerutil.SetControllerReference(sh, current, r.Scheme); err != nil {
			return err
		}
		if err := r.Update(ctx, current); err != nil {
			return err
		}
	}

	st.KubeconfigSecretRef = &apeirov1alpha1.KubeconfigSecretRef{Name: secretName}
	st.KubeconfigExpires = &metav1.Time{Time: expires}
	return nil
}

// kubeconfigSecretName is the flavor-qualified Secret name next to the CR.
func kubeconfigSecretName(name, kind string) string {
	return name + "-" + strings.ToLower(kind) + "-kubeconfig"
}

func (r *ShootReconciler) reconcileDelete(ctx context.Context, sh FlavorShoot) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(sh, shootFinalizer) {
		return ctrl.Result{}, nil
	}

	g, err := r.gardener(ctx, sh.GetNamespace())
	if err != nil {
		return ctrl.Result{RequeueAfter: providerRequeue},
			r.patchDeleteStatus(ctx, sh, "GardenerUnavailable", err.Error())
	}

	shootName := gardenShootName(r.KindName, sh.GetNamespace(), sh.GetName())
	var gone bool
	if uid := sh.GetAnnotations()[AdoptShootUIDAnnotation]; uid != "" {
		guarded, ok := g.(interface {
			DeleteShootWithUID(context.Context, string, string) (bool, error)
		})
		if !ok {
			return ctrl.Result{}, fmt.Errorf("Gardener client does not support adopted Shoot deletion")
		}
		gone, err = guarded.DeleteShootWithUID(ctx, shootName, uid)
	} else {
		gone, err = g.DeleteShoot(ctx, shootName)
	}
	if err != nil {
		return ctrl.Result{}, err
	}
	if !gone {
		return ctrl.Result{RequeueAfter: provisioningRequeue},
			r.patchDeleteStatus(ctx, sh, "ShootDeleting",
				fmt.Sprintf("waiting for Gardener Shoot %q to be deleted", shootName))
	}

	controllerutil.RemoveFinalizer(sh, shootFinalizer)
	return ctrl.Result{}, r.Update(ctx, sh)
}

// gardener loads the Gardener kubeconfig Secret and builds the client.
func (r *ShootReconciler) gardener(ctx context.Context, namespace string) (Gardener, error) {
	ref, err := resolveKubeconfigSecretRef(r.KubeconfigSource, namespace,
		r.GlobalKubeconfigSecretName, r.GlobalKubeconfigSecretNamespace, r.ClientKubeconfigSecretName)
	if err != nil {
		return nil, err
	}
	secret := &corev1.Secret{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: ref.Namespace, Name: ref.Name}, secret); err != nil {
		return nil, fmt.Errorf("gardener kubeconfig Secret %s/%s: %w", ref.Namespace, ref.Name, err)
	}
	kubeconfig, ok := secret.Data[kubeconfigKey]
	if !ok || len(kubeconfig) == 0 {
		return nil, fmt.Errorf("gardener kubeconfig Secret %s/%s has no %q key", ref.Namespace, ref.Name, kubeconfigKey)
	}
	return r.NewGardener(kubeconfig, r.defaults.targetNamespace)
}

// scpcExists reports whether the NamespaceReconciler has materialised this
// flavor's SCPC in the namespace. A missing CRD counts as "not present".
func (r *ShootReconciler) scpcExists(ctx context.Context, namespace string) (bool, error) {
	scpc := &unstructured.Unstructured{}
	scpc.SetGroupVersionKind(scpcGVK)
	err := r.Get(ctx, types.NamespacedName{Namespace: namespace, Name: r.SCPCName}, scpc)
	if apierrors.IsNotFound(err) || apimeta.IsNoMatchError(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func (r *ShootReconciler) patchStatus(ctx context.Context, sh FlavorShoot, scpcPresent bool, phase, reason, message string) error {
	st := sh.GetShootStatus()
	st.ObservedGeneration = sh.GetGeneration()
	st.Phase = phase
	st.ShootName = gardenShootName(r.KindName, sh.GetNamespace(), sh.GetName())

	st.ProviderConfigs = []string{r.SCPCName}
	if !scpcPresent {
		st.ProviderConfigs = nil
	}

	status := metav1.ConditionFalse
	if phase == phaseReady {
		status = metav1.ConditionTrue
	}
	apimeta.SetStatusCondition(&st.Conditions, metav1.Condition{
		Type:               conditionReady,
		Status:             status,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: sh.GetGeneration(),
	})

	return r.Status().Update(ctx, sh)
}

func (r *ShootReconciler) patchDeleteStatus(ctx context.Context, sh FlavorShoot, reason, message string) error {
	st := sh.GetShootStatus()
	st.Phase = phaseDeleting
	apimeta.SetStatusCondition(&st.Conditions, metav1.Condition{
		Type:               conditionReady,
		Status:             metav1.ConditionFalse,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: sh.GetGeneration(),
	})
	return r.Status().Update(ctx, sh)
}

// SetupWithManager sets up the controller with the Manager.
func (r *ShootReconciler) SetupWithManager(mgr ctrl.Manager) error {
	defaults, err := parseFlavorDefaults(r.Manifest)
	if err != nil {
		return fmt.Errorf("parse flavor defaults for %s: %w", r.ControllerName, err)
	}
	r.defaults = defaults
	if r.NewGardener == nil {
		r.NewGardener = NewGardener
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(r.New()).
		Named(r.ControllerName).
		Complete(r)
}

// validateRawShoot checks tenant manifests before management or remote access.
// The embedded default manifests are operator configuration.
func (r *ShootReconciler) validateRawShoot(sh FlavorShoot) error {
	text := sh.GetSpecText()
	if strings.TrimSpace(text) == "" {
		return nil
	}
	shoot, err := parseShootManifest(text)
	if err != nil {
		return err
	}
	return r.validateShootReferences(shoot)
}

func (r *ShootReconciler) validateShootReferences(shoot *unstructured.Unstructured) error {
	for _, ref := range []struct{ field, purpose string }{
		{"credentialsBindingName", secretpolicy.GardenerCredentialBinding},
		{"secretBindingName", secretpolicy.GardenerSecretBinding},
	} {
		name, found, err := unstructured.NestedString(shoot.Object, "spec", ref.field)
		if err != nil {
			return fmt.Errorf("spec.%s: %w", ref.field, err)
		}
		if found {
			if err := r.SecretPolicy.Require(r.defaults.targetNamespace, name, ref.purpose); err != nil {
				return fmt.Errorf("spec.%s: %w", ref.field, err)
			}
		}
	}
	providers, _, err := unstructured.NestedSlice(shoot.Object, "spec", "dns", "providers")
	if err != nil {
		return fmt.Errorf("spec.dns.providers: %w", err)
	}
	for i, value := range providers {
		provider, ok := value.(map[string]interface{})
		if !ok {
			return fmt.Errorf("spec.dns.providers[%d] must be an object", i)
		}
		if err := r.validateDNSProvider(provider); err != nil {
			return fmt.Errorf("spec.dns.providers[%d]: %w", i, err)
		}
	}
	return nil
}

func (r *ShootReconciler) validateDNSCredentialsRef(ref map[string]interface{}) error {
	apiVersion, _, err := unstructured.NestedString(ref, str_shoot_controller_apiVersionKey)
	if err != nil || apiVersion != "v1" {
		return fmt.Errorf("%w: apiVersion must be v1", secretpolicy.ErrDenied)
	}
	kind, _, err := unstructured.NestedString(ref, "kind")
	if err != nil || kind != "Secret" {
		return fmt.Errorf("%w: kind must be Secret", secretpolicy.ErrDenied)
	}
	name, _, err := unstructured.NestedString(ref, str_shoot_controller_nameKey)
	if err != nil {
		return fmt.Errorf("name: %w", err)
	}
	namespace, _, err := unstructured.NestedString(ref, str_shoot_controller_namespaceKey)
	if err != nil {
		return fmt.Errorf("namespace: %w", err)
	}
	if namespace == "" {
		namespace = r.defaults.targetNamespace
	}
	return r.SecretPolicy.Require(namespace, name, secretpolicy.GardenerDNS)
}

func (r *ShootReconciler) validateDNSProvider(provider map[string]interface{}) error {
	name, found, err := unstructured.NestedString(provider, "secretName")
	if err != nil {
		return fmt.Errorf("secretName: %w", err)
	}
	if found {
		if err := r.SecretPolicy.Require(r.defaults.targetNamespace, name, secretpolicy.GardenerDNS); err != nil {
			return fmt.Errorf("secretName: %w", err)
		}
	}

	ref, found, err := unstructured.NestedMap(provider, "credentialsRef")
	if err != nil {
		return fmt.Errorf("credentialsRef: %w", err)
	}
	if found {
		if err := r.validateDNSCredentialsRef(ref); err != nil {
			return fmt.Errorf("credentialsRef: %w", err)
		}
	}
	return nil
}
