package controllers

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/fluxcd/pkg/apis/meta"
	"github.com/fluxcd/pkg/runtime/conditions"
	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	"github.com/stretchr/testify/require"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/dynamic"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/open-component-model/ocm-controller/api/v1alpha1"
	ocmfakes "github.com/open-component-model/ocm-controller/pkg/ocm/fakes"
)

// nopRecorder discards events. Unlike the buffered fake recorders, it never blocks
// the reconciler, which matters because the controller keeps retrying in the background.
type nopRecorder struct{}

func (nopRecorder) Eventf(_, _ runtime.Object, _, _, _, _ string, _ ...any) {}

func (nopRecorder) AnnotatedEventf(_, _ runtime.Object, _ map[string]string, _, _, _, _ string, _ ...any) {
}

// The Localization controller also watches GitRepositories, so the CRD must exist for the manager to start.
var gitRepositoryCRD = &apiextensionsv1.CustomResourceDefinition{
	ObjectMeta: metav1.ObjectMeta{Name: "gitrepositories.source.toolkit.fluxcd.io"},
	Spec: apiextensionsv1.CustomResourceDefinitionSpec{
		Group: sourcev1.GroupVersion.Group,
		Names: apiextensionsv1.CustomResourceDefinitionNames{
			Kind: sourcev1.GitRepositoryKind, ListKind: "GitRepositoryList",
			Plural: "gitrepositories", Singular: "gitrepository",
		},
		Scope: apiextensionsv1.NamespaceScoped,
		Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{
			Name: sourcev1.GroupVersion.Version, Served: true, Storage: true,
			Subresources: &apiextensionsv1.CustomResourceSubresources{Status: &apiextensionsv1.CustomResourceSubresourceStatus{}},
			Schema: &apiextensionsv1.CustomResourceValidation{OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{
				Type: "object", XPreserveUnknownFields: new(true),
			}},
		}},
	},
}

// TestLocalizationRequeuedAfterSourceReadyFlip is a regression test: a Localization that hit
// SourceRefNotReady (and therefore returned without requeueing) must be reconciled again when its
// source ComponentVersion becomes Ready, even if the ComponentVersion's version didn't change.
func TestLocalizationRequeuedAfterSourceReadyFlip(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS not set; run via setup-envtest")
	}

	testEnv := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "deploy", "crds")},
		CRDs:                  []*apiextensionsv1.CustomResourceDefinition{gitRepositoryCRD},
		ErrorIfCRDPathMissing: true,
	}
	cfg, err := testEnv.Start()
	require.NoError(t, err)
	t.Cleanup(func() { _ = testEnv.Stop() })

	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	require.NoError(t, sourcev1.AddToScheme(scheme))

	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:     scheme,
		Metrics:    metricsserver.Options{BindAddress: "0"},
		Controller: config.Controller{SkipNameValidation: new(true)},
	})
	require.NoError(t, err)

	dynClient := dynamic.NewForConfigOrDie(cfg)
	require.NoError(t, (&LocalizationReconciler{
		Client:        mgr.GetClient(),
		DynamicClient: dynClient,
		Scheme:        scheme,
		EventRecorder: nopRecorder{},
		// Once the source is ready, the reconciler gets this far. With no resourceRef on the
		// source, the mutation step fails cleanly with ReconcileMutationObjectFailed, which
		// proves the Localization was reconciled after the source became ready.
		MutationReconciler: MutationReconcileLooper{
			Client:        mgr.GetClient(),
			DynamicClient: dynClient,
			Scheme:        scheme,
			OCMClient:     &ocmfakes.MockFetcher{},
		},
	}).SetupWithManager(mgr))

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = mgr.Start(ctx) }()

	k8s, err := client.New(cfg, client.Options{Scheme: scheme})
	require.NoError(t, err)

	// 1. A ComponentVersion that has a reconciled version but is currently NOT ready
	//    (e.g. the OCM registry is briefly unavailable).
	cv := &v1alpha1.ComponentVersion{
		ObjectMeta: metav1.ObjectMeta{Name: "flaky-cv", Namespace: "default"},
		Spec:       *DefaultComponent.Spec.DeepCopy(),
	}
	require.NoError(t, k8s.Create(ctx, cv))
	cv.Status.ReconciledVersion = "v0.0.1"
	conditions.MarkFalse(cv, meta.ReadyCondition, v1alpha1.CheckVersionFailedReason, "registry unavailable")
	require.NoError(t, k8s.Status().Update(ctx, cv))

	// 2. A Localization pointing at it reconciles, hits SourceRefNotReady and returns ctrl.Result{}.
	loc := &v1alpha1.Localization{
		ObjectMeta: metav1.ObjectMeta{Name: "loc", Namespace: "default"},
		Spec: v1alpha1.MutationSpec{
			Interval: metav1.Duration{Duration: 10 * time.Minute},
			SourceRef: v1alpha1.ObjectReference{NamespacedObjectKindReference: meta.NamespacedObjectKindReference{
				Kind: v1alpha1.ComponentVersionKind, Name: cv.Name,
			}},
		},
	}
	require.NoError(t, k8s.Create(ctx, loc))

	require.Eventually(t, func() bool {
		got := &v1alpha1.Localization{}
		return k8s.Get(ctx, client.ObjectKeyFromObject(loc), got) == nil &&
			conditions.GetReason(got, meta.ReadyCondition) == v1alpha1.SourceRefNotReadyReason
	}, 20*time.Second, 100*time.Millisecond, "localization never reported SourceRefNotReady")

	// 3. The ComponentVersion recovers: Ready=True, same reconciled version.
	require.NoError(t, k8s.Get(ctx, client.ObjectKeyFromObject(cv), cv))
	conditions.MarkTrue(cv, meta.ReadyCondition, meta.SucceededReason, "Applied version: v0.0.1")
	require.NoError(t, k8s.Status().Update(ctx, cv))

	// 4. The Localization must be reconciled again and get past the readiness check. Without the
	//    fix it stays in SourceRefNotReady indefinitely (its 10m interval never gets scheduled).
	require.Eventually(t, func() bool {
		got := &v1alpha1.Localization{}
		return k8s.Get(ctx, client.ObjectKeyFromObject(loc), got) == nil &&
			conditions.GetReason(got, meta.ReadyCondition) == v1alpha1.ReconcileMutationObjectFailedReason
	}, 10*time.Second, 100*time.Millisecond, "localization was not reconciled after its source became ready")
}
