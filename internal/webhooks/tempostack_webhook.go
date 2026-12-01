package webhooks

import (
	"context"
	"fmt"
	"math"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/imdario/mergo"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	configv1alpha1 "github.com/grafana-community/tempo-operator/api/config/v1alpha1"
	"github.com/grafana-community/tempo-operator/api/tempo/v1alpha1"
	"github.com/grafana-community/tempo-operator/internal/autodetect"
	"github.com/grafana-community/tempo-operator/internal/handlers/storage"
	"github.com/grafana-community/tempo-operator/internal/manifests/manifestutils"
	"github.com/grafana-community/tempo-operator/internal/manifests/naming"
	"github.com/grafana-community/tempo-operator/internal/status"
)

var (
	zeroQuantity            = resource.MustParse("0Gi")
	tenGBQuantity           = resource.MustParse("10Gi")
	defaultServicesDuration = metav1.Duration{Duration: time.Hour * 24 * 3}
	defaultTimeout          = metav1.Duration{Duration: time.Second * 30}
)

// applyDefaultPodSecurityContext merges fields from defaultPSC into the target psc.
// If psc is nil, it creates a new PodSecurityContext with the defaults.
// If psc has nil fields, it fills them with values from defaultPSC.
func applyDefaultPodSecurityContext(psc **corev1.PodSecurityContext, defaultPSC *corev1.PodSecurityContext) {
	if defaultPSC == nil {
		return
	}
	if *psc == nil {
		*psc = defaultPSC.DeepCopy()
		return
	}
	// Merge default values into existing PSC (only fills nil/zero fields)
	_ = mergo.Merge(*psc, defaultPSC)
}

// TempoStackWebhook provides webhooks for TempoStack CR.
type TempoStackWebhook struct {
}

const defaultRouteGatewayTLSTermination = v1alpha1.TLSRouteTerminationTypeReencrypt
const defaultUITLSTermination = v1alpha1.TLSRouteTerminationTypeEdge

// SetupWebhookWithManager initializes the webhook.
func (w *TempoStackWebhook) SetupWebhookWithManager(mgr ctrl.Manager, ctrlConfig configv1alpha1.ProjectConfig) error {
	return ctrl.NewWebhookManagedBy(mgr, &v1alpha1.TempoStack{}).
		WithDefaulter(NewDefaulter(ctrlConfig)).
		WithValidator(&validator{client: mgr.GetClient(), ctrlConfig: ctrlConfig}).
		Complete()
}

//+kubebuilder:webhook:path=/mutate-tempo-grafana-com-v1alpha1-tempostack,mutating=true,failurePolicy=fail,sideEffects=None,groups=tempo.grafana.com,resources=tempostacks,verbs=create;update,versions=v1alpha1,name=mtempostack.tempo.grafana.com,admissionReviewVersions=v1

// NewDefaulter creates a new instance of Defaulter, which implements functions for setting defaults on the Tempo CR.
func NewDefaulter(ctrlConfig configv1alpha1.ProjectConfig) *Defaulter {
	return &Defaulter{
		ctrlConfig: ctrlConfig,
	}
}

// Defaulter implements the CustomDefaulter interface.
type Defaulter struct {
	ctrlConfig configv1alpha1.ProjectConfig
}

// replicasForComponent returns the size's default replica count for the given
// component, or the provided fallback when the size does not scale that component
// (empty size or 1x.demo).
func replicasForComponent(size v1alpha1.TempoStackSize, component string, fallback *int32) *int32 {
	if replicas := manifestutils.ReplicasForComponent(size, component); replicas != nil {
		return replicas
	}
	return fallback
}

// Default applies default values to a Kubernetes object.
func (d *Defaulter) Default(ctx context.Context, r *v1alpha1.TempoStack) error {
	log := ctrl.LoggerFrom(ctx).WithName("tempostack-webhook")
	log.V(1).Info("running defaulter webhook", "name", r.Name)

	if r.Labels == nil {
		r.Labels = map[string]string{}
	}
	if r.Labels["app.kubernetes.io/managed-by"] == "" {
		r.Labels["app.kubernetes.io/managed-by"] = "tempo-operator"
	}
	r.Labels["tempo.grafana.com/distribution"] = d.ctrlConfig.Distribution

	if r.Spec.ServiceAccount == "" {
		r.Spec.ServiceAccount = naming.DefaultServiceAccountName(r.Name)
	}

	if r.Spec.Retention.Global.Traces.Duration == 0 {
		r.Spec.Retention.Global.Traces.Duration = 48 * time.Hour
	}

	if r.Spec.StorageSize.Cmp(zeroQuantity) <= 0 {
		r.Spec.StorageSize = tenGBQuantity
	}

	if r.Spec.SearchSpec.DefaultResultLimit == nil {
		defaultDefaultResultLimit := 20
		r.Spec.SearchSpec.DefaultResultLimit = &defaultDefaultResultLimit
	}

	defaultComponentReplicas := ptr.To(int32(1))
	defaultReplicationFactor := 1

	// Default replication factor if not specified.
	// If size is specified, use size's default RF, otherwise use 1.
	effectiveRF := defaultReplicationFactor
	if r.Spec.ReplicationFactor == 0 {
		if r.Spec.Size != "" {
			sizeRF := manifestutils.ReplicationFactorForSize(r.Spec.Size)
			if sizeRF > 0 {
				effectiveRF = sizeRF
			}
		}
	} else {
		effectiveRF = r.Spec.ReplicationFactor
	}

	// Default replicas for all components if not specified.
	if r.Spec.Template.Ingester.Replicas == nil {
		// When size is specified, ensure ingester replicas meet quorum requirements.
		// Quorum = floor(RF/2) + 1, and we need at least quorum replicas.
		if r.Spec.Size != "" {
			minIngesterReplicas := int32(math.Floor(float64(effectiveRF)/2.0) + 1)
			r.Spec.Template.Ingester.Replicas = ptr.To(minIngesterReplicas)
		} else {
			r.Spec.Template.Ingester.Replicas = defaultComponentReplicas
		}
	}
	// Default replicas for the stateless components. When a size is set, use the
	// size's per-component replica count (>=2 for HA on non-demo sizes); otherwise
	// fall back to a single replica. User-set replicas are preserved.
	if r.Spec.Template.Distributor.Replicas == nil {
		r.Spec.Template.Distributor.Replicas = replicasForComponent(r.Spec.Size, manifestutils.DistributorComponentName, defaultComponentReplicas)
	}
	if r.Spec.Template.Compactor.Replicas == nil {
		r.Spec.Template.Compactor.Replicas = replicasForComponent(r.Spec.Size, manifestutils.CompactorComponentName, defaultComponentReplicas)
	}
	if r.Spec.Template.Querier.Replicas == nil {
		r.Spec.Template.Querier.Replicas = replicasForComponent(r.Spec.Size, manifestutils.QuerierComponentName, defaultComponentReplicas)
	}

	if r.Spec.Template.QueryFrontend.Replicas == nil {
		r.Spec.Template.QueryFrontend.Replicas = replicasForComponent(r.Spec.Size, manifestutils.QueryFrontendComponentName, defaultComponentReplicas)
	}

	if r.Spec.Template.Gateway.Replicas == nil {
		r.Spec.Template.Gateway.Replicas = replicasForComponent(r.Spec.Size, manifestutils.GatewayComponentName, defaultComponentReplicas)
	}

	// The metrics-generator is only deployed when enabled; unlike the other
	// components it is not defaulted to a single replica when no size is set, so
	// only apply the size-derived replica count here.
	if r.Spec.Template.MetricsGenerator.Replicas == nil {
		if replicas := manifestutils.ReplicasForComponent(r.Spec.Size, manifestutils.MetricsGeneratorComponentName); replicas != nil {
			r.Spec.Template.MetricsGenerator.Replicas = replicas
		}
	}

	// Set replication factor (we already computed effectiveRF above).
	if r.Spec.ReplicationFactor == 0 {
		r.Spec.ReplicationFactor = effectiveRF
	}

	// if tenant mode is Openshift, ingress type should be route by default.
	if r.Spec.Tenants != nil && r.Spec.Tenants.Mode == v1alpha1.ModeOpenShift && r.Spec.Template.Gateway.Ingress.Type == "" {
		r.Spec.Template.Gateway.Ingress.Type = v1alpha1.IngressTypeRoute
	}

	if r.Spec.Template.Gateway.Ingress.Type == v1alpha1.IngressTypeRoute && r.Spec.Template.Gateway.Ingress.Route.Termination == "" {
		r.Spec.Template.Gateway.Ingress.Route.Termination = defaultRouteGatewayTLSTermination
	}

	// Terminate TLS of the JaegerQuery Route on the Edge by default
	if r.Spec.Template.QueryFrontend.JaegerQuery.Ingress.Type == v1alpha1.IngressTypeRoute && r.Spec.Template.QueryFrontend.JaegerQuery.Ingress.Route.Termination == "" {
		r.Spec.Template.QueryFrontend.JaegerQuery.Ingress.Route.Termination = defaultUITLSTermination
	}

	// Enable IPv6 if the operator pod (and therefore most likely all other pods) only have IPv6 addresses assigned
	if r.Spec.HashRing.MemberList.EnableIPv6 == nil {
		if autodetect.DetectIPv6Only([]string{"eth0", "en0"}) {
			r.Spec.HashRing.MemberList.EnableIPv6 = ptr.To(true)
		}
	}

	if r.Spec.Template.QueryFrontend.JaegerQuery.ServicesQueryDuration == nil {
		r.Spec.Template.QueryFrontend.JaegerQuery.ServicesQueryDuration = &defaultServicesDuration
	}

	if d.ctrlConfig.Gates.OpenShift.OauthProxy.DefaultEnabled {
		if r.Spec.Template.QueryFrontend.JaegerQuery.Authentication == nil && r.Spec.Template.QueryFrontend.JaegerQuery.Ingress.Type == v1alpha1.IngressTypeRoute {
			r.Spec.Template.QueryFrontend.JaegerQuery.Authentication = &v1alpha1.JaegerQueryAuthenticationSpec{
				Enabled: true,
			}
		}
	}

	if r.Spec.Template.QueryFrontend.JaegerQuery.Authentication != nil && r.Spec.Template.QueryFrontend.JaegerQuery.Authentication.Enabled {
		if len(strings.TrimSpace(r.Spec.Template.QueryFrontend.JaegerQuery.Authentication.SAR)) == 0 {
			defaultSAR := fmt.Sprintf("{\"namespace\": \"%s\", \"resource\": \"pods\", \"verb\": \"get\"}", r.Namespace)
			r.Spec.Template.QueryFrontend.JaegerQuery.Authentication.SAR = defaultSAR

		}
	}

	if r.Spec.Template.MetricsGenerator.Enabled {
		if len(r.Spec.Template.MetricsGenerator.Processors) == 0 {
			r.Spec.Template.MetricsGenerator.Processors = []string{"span-metrics", "service-graphs", "local-blocks"}
		}
	}

	if r.Spec.Timeout.Duration == 0 {
		r.Spec.Timeout = defaultTimeout
	}

	// Apply default pod security context from config to all components
	defaultPSC := d.ctrlConfig.Gates.DefaultPodSecurityContext
	applyDefaultPodSecurityContext(&r.Spec.Template.Ingester.PodSecurityContext, defaultPSC)
	applyDefaultPodSecurityContext(&r.Spec.Template.Distributor.PodSecurityContext, defaultPSC)
	applyDefaultPodSecurityContext(&r.Spec.Template.Compactor.PodSecurityContext, defaultPSC)
	applyDefaultPodSecurityContext(&r.Spec.Template.Querier.PodSecurityContext, defaultPSC)
	applyDefaultPodSecurityContext(&r.Spec.Template.QueryFrontend.PodSecurityContext, defaultPSC)
	applyDefaultPodSecurityContext(&r.Spec.Template.Gateway.PodSecurityContext, defaultPSC)

	return nil
}

//+kubebuilder:webhook:path=/validate-tempo-grafana-com-v1alpha1-tempostack,mutating=false,failurePolicy=fail,sideEffects=None,groups=tempo.grafana.com,resources=tempostacks,verbs=create;update;delete,versions=v1alpha1,name=vtempostack.tempo.grafana.com,admissionReviewVersions=v1

type validator struct {
	client     client.Client
	ctrlConfig configv1alpha1.ProjectConfig
}

func (v *validator) ValidateCreate(ctx context.Context, tempo *v1alpha1.TempoStack) (admission.Warnings, error) {
	return v.validate(ctx, tempo)
}

func (v *validator) ValidateUpdate(ctx context.Context, oldTempo, newTempo *v1alpha1.TempoStack) (admission.Warnings, error) {
	if newTempo.GetDeletionTimestamp() != nil &&
		controllerutil.ContainsFinalizer(oldTempo, v1alpha1.TempoFinalizer) && !controllerutil.ContainsFinalizer(newTempo, v1alpha1.TempoFinalizer) {
		// Do not validate if the specs are the same and only finalizer was removed
		// This is to avoid a situation when kubectl delete -f file.yaml is run and the file contains
		// Tempo CR and custom SA or storage secret. The reconcile loop will remove the finalizer and trigger the webhook which would fail.
		return nil, nil
	}

	return v.validate(ctx, newTempo)
}

func (v *validator) ValidateDelete(_ context.Context, tempo *v1alpha1.TempoStack) (admission.Warnings, error) {
	status.ClearTempoStackMetrics(tempo.Namespace, tempo.Name)
	return nil, nil
}

// validatePodOverrides verifies that the user requesting the change has permission to create pods
// if custom container images, a custom ServiceAccount or environment variables are set.
// Otherwise a user with permission to create TempoStack CRs, but without permission to create pods,
// could let the operator create pods with arbitrary images, ServiceAccounts or Secrets exposed as environment variables.
//
// Images which are equal to the default images of the operator are not considered custom images.
func (v *validator) validatePodOverrides(ctx context.Context, tempo v1alpha1.TempoStack) field.ErrorList {
	var paths []*field.Path
	images := tempo.Spec.Images
	defaultImages := v.ctrlConfig.DefaultImages
	imagesPath := field.NewPath("spec", "images")

	if images.Tempo != "" && images.Tempo != defaultImages.Tempo {
		paths = append(paths, imagesPath.Child("tempo"))
	}
	if images.TempoQuery != "" && images.TempoQuery != defaultImages.TempoQuery {
		paths = append(paths, imagesPath.Child("tempoQuery"))
	}
	if images.JaegerQuery != "" && images.JaegerQuery != defaultImages.JaegerQuery {
		paths = append(paths, imagesPath.Child("jaegerQuery"))
	}
	if images.TempoGateway != "" && images.TempoGateway != defaultImages.TempoGateway {
		paths = append(paths, imagesPath.Child("tempoGateway"))
	}
	if images.TempoGatewayOpa != "" && images.TempoGatewayOpa != defaultImages.TempoGatewayOpa {
		paths = append(paths, imagesPath.Child("tempoGatewayOpa"))
	}
	if images.OauthProxy != "" && images.OauthProxy != defaultImages.OauthProxy {
		paths = append(paths, imagesPath.Child("oauthProxy"))
	}
	if tempo.Spec.ServiceAccount != "" && tempo.Spec.ServiceAccount != naming.DefaultServiceAccountName(tempo.Name) {
		paths = append(paths, field.NewPath("spec", "serviceAccount"))
	}
	if len(tempo.Spec.Env) > 0 {
		paths = append(paths, field.NewPath("spec", "env"))
	}
	if len(tempo.Spec.EnvFrom) > 0 {
		paths = append(paths, field.NewPath("spec", "envFrom"))
	}

	if len(paths) == 0 {
		return nil
	}

	err := validatePodCreatePermission(ctx, v.client, tempo.Namespace)
	if err == nil {
		return nil
	}

	var allErrs field.ErrorList
	for _, path := range paths {
		allErrs = append(allErrs, field.Forbidden(path, fmt.Sprintf("setting this field requires permission to create pods: %v", err)))
	}
	return allErrs
}

func (v *validator) validateServiceAccount(ctx context.Context, tempo v1alpha1.TempoStack) field.ErrorList {
	var allErrs field.ErrorList

	// the default service account gets created later in the reconciliation loop
	if tempo.Spec.ServiceAccount != naming.DefaultServiceAccountName(tempo.Name) {
		// check if custom service account exists
		serviceAccount := &corev1.ServiceAccount{}
		err := v.client.Get(ctx, types.NamespacedName{Namespace: tempo.Namespace, Name: tempo.Spec.ServiceAccount}, serviceAccount)
		if err != nil {
			allErrs = append(allErrs, field.Invalid(
				field.NewPath("spec").Child("serviceAccount"),
				tempo.Spec.ServiceAccount,
				err.Error(),
			))
		}
	}
	return allErrs
}

func (v *validator) validateStorage(ctx context.Context, tempo v1alpha1.TempoStack) (admission.Warnings, field.ErrorList) {
	var warnings admission.Warnings

	params, errs := storage.GetStorageParamsForTempoStack(ctx, v.client, tempo)
	if len(errs) == 1 && (strings.HasPrefix(errs[0].Detail, storage.ErrFetchingSecret) || strings.HasPrefix(errs[0].Detail, storage.ErrFetchingConfigMap)) {
		// Do not fail the validation if the storage secret or TLS CA ConfigMap is not found, the user can create these objects later.
		// The operator will remain in a ConfigurationError status condition until the storage secret is created.
		return admission.Warnings{errs[0].Detail}, field.ErrorList{}
	}

	// An https:// S3 endpoint connects over TLS regardless of spec.storage.tls.enabled,
	// which only controls the custom CA/certificate configuration.
	if params.CredentialMode == v1alpha1.CredentialModeStatic && params.S3 != nil && !params.S3.Insecure && !tempo.Spec.Storage.TLS.Enabled {
		warnings = append(warnings, "the S3 endpoint uses https://, therefore the connection to object storage will use TLS even though spec.storage.tls.enabled is false")
	}

	return warnings, errs
}

func (v *validator) validateReplicationFactor(tempo v1alpha1.TempoStack) field.ErrorList {
	// Validate minimum quorum on ingestors according to replicas and replication factor
	replicatonFactor := tempo.Spec.ReplicationFactor
	// Ingester replicas should not be nil at this point, due defauler.
	ingesterReplicas := int(*tempo.Spec.Template.Ingester.Replicas)
	quorum := int(math.Floor(float64(replicatonFactor)/2.0) + 1)
	// if ingester replicas less than quorum (which depends on replication factor), then doesn't allow to deploy as it is an
	// invalid configuration. Quorum equal to replicas doesn't allow you to lose ingesters but is a valid configuration.
	if ingesterReplicas < quorum {
		path := field.NewPath("spec").Child("ReplicationFactor")
		return field.ErrorList{
			field.Invalid(path, replicatonFactor,
				fmt.Sprintf("replica factor of %d requires at least %d ingester replicas", replicatonFactor, quorum),
			)}
	}
	return nil
}

// validateReplicationZones validates that every zone defines a distinct topology key, as otherwise
// the ingester pods can never satisfy the topology spread constraints.
func (v *validator) validateReplicationZones(tempo v1alpha1.TempoStack) field.ErrorList {
	if !tempo.Spec.ZoneAwarenessEnabled() {
		return nil
	}

	topologyKeys := map[string]bool{}
	for i, zone := range tempo.Spec.ReplicationZones {
		if topologyKeys[zone.TopologyKey] {
			return field.ErrorList{
				field.Duplicate(
					field.NewPath("spec").Child("replicationZones").Index(i).Child("topologyKey"),
					zone.TopologyKey,
				)}
		}
		topologyKeys[zone.TopologyKey] = true
	}

	return nil
}

// jaegerQueryDeprecationWarning is returned when the deprecated Jaeger Query component is enabled.
const jaegerQueryDeprecationWarning = "spec.template.queryFrontend.jaegerQuery.enabled is deprecated and will be removed in a future release"

// validateJaegerQueryDeprecation warns that the Jaeger Query component is deprecated.
// The stack keeps working, therefore this is a warning and not an error.
func (v *validator) validateJaegerQueryDeprecation(tempo v1alpha1.TempoStack) admission.Warnings {
	if tempo.Spec.Template.QueryFrontend.JaegerQuery.Enabled {
		return admission.Warnings{jaegerQueryDeprecationWarning}
	}
	return nil
}

func (v *validator) validateQueryFrontend(tempo v1alpha1.TempoStack) field.ErrorList {
	path := field.NewPath("spec").Child("template").Child("queryFrontend").Child("jaegerQuery").Child("ingress").Child("type")

	if tempo.Spec.Template.QueryFrontend.JaegerQuery.Ingress.Type.IsEnabled() && !tempo.Spec.Template.QueryFrontend.JaegerQuery.Enabled {
		return field.ErrorList{field.Invalid(
			path,
			tempo.Spec.Template.QueryFrontend.JaegerQuery.Ingress.Type,
			"Ingress cannot be enabled if jaegerQuery is disabled",
		)}
	}

	if tempo.Spec.Template.QueryFrontend.JaegerQuery.Ingress.Type == v1alpha1.IngressTypeRoute && !v.ctrlConfig.Gates.OpenShift.OpenShiftRoute {
		return field.ErrorList{field.Invalid(
			path,
			tempo.Spec.Template.QueryFrontend.JaegerQuery.Ingress.Type,
			"Please enable the featureGates.openshift.openshiftRoute feature gate to use Routes",
		)}
	}

	if tempo.Spec.Template.QueryFrontend.JaegerQuery.MonitorTab.Enabled {
		prometheusEndpointPath := field.NewPath("spec").Child("template").Child("queryFrontend").Child("jaegerQuery").Child("monitorTab").Child("prometheusEndpoint")
		if tempo.Spec.Template.QueryFrontend.JaegerQuery.MonitorTab.PrometheusEndpoint == "" {
			return field.ErrorList{field.Invalid(
				prometheusEndpointPath,
				tempo.Spec.Template.QueryFrontend.JaegerQuery.MonitorTab.PrometheusEndpoint,
				"Prometheus endpoint must be set when monitoring is enabled",
			)}
		}
	}

	return nil
}

func (v *validator) validateGateway(ctx context.Context, tempo v1alpha1.TempoStack) (admission.Warnings, field.ErrorList) {
	path := field.NewPath("spec").Child("template").Child("gateway").Child("enabled")
	if tempo.Spec.Template.Gateway.Enabled {
		if tempo.Spec.Template.QueryFrontend.JaegerQuery.Ingress.Type.IsEnabled() {
			return nil, field.ErrorList{
				field.Invalid(path, tempo.Spec.Template.Gateway.Enabled,
					"cannot enable gateway and jaeger query ingress at the same time, please use the Jaeger UI from the gateway",
				)}
		}
		if tempo.Spec.Template.Gateway.RBAC.Enabled && tempo.Spec.Template.QueryFrontend.JaegerQuery.Enabled {
			return nil, field.ErrorList{
				field.Invalid(path, tempo.Spec.Template.Gateway.RBAC.Enabled,
					"cannot enable gateway and jaeger query at the same time. The Jaeger UI does not support query RBAC",
				)}
		}

		if tempo.Spec.Tenants == nil {
			return nil, field.ErrorList{
				field.Invalid(path, tempo.Spec.Template.Gateway.Enabled,
					"to enable the gateway, please configure tenants",
				)}
		}

		if tempo.Spec.Template.Gateway.Ingress.Type == v1alpha1.IngressTypeRoute && !v.ctrlConfig.Gates.OpenShift.OpenShiftRoute {
			return nil, field.ErrorList{field.Invalid(
				field.NewPath("spec").Child("template").Child("gateway").Child("ingress").Child("type"),
				tempo.Spec.Template.Gateway.Ingress.Type,
				"please enable the featureGates.openshift.openshiftRoute feature gate to use Routes",
			)}
		}

		if tempo.Spec.Template.Gateway.Enabled && tempo.Spec.Template.Distributor.TLS.Enabled {
			return nil, field.ErrorList{field.Invalid(
				field.NewPath("spec").Child("template").Child("gateway").Child("enabled"),
				tempo.Spec.Template.Gateway.Enabled,
				"Cannot enable gateway and distributor TLS at the same time",
			)}
		}

		if tempo.Spec.Tenants != nil && tempo.Spec.Tenants.Mode == v1alpha1.ModeOpenShift {
			err := validateGatewayOpenShiftModeRBAC(ctx, v.client)
			if err != nil {
				return nil, field.ErrorList{field.Forbidden(
					field.NewPath("spec").Child("tenants").Child("mode"),
					fmt.Sprintf("Cannot enable OpenShift tenancy mode: %v", err),
				)}
			}
		}
	} else {
		// Gateway disabled

		if v.ctrlConfig.Gates.OpenShift.NoAuthWarning {
			return admission.Warnings{"TempoStack instances without gateway provide no authentication or authorization on the ingest or query paths, and are not supported on OpenShift"}, nil
		}
	}

	return nil, nil
}

func (v *validator) validateObservability(tempo v1alpha1.TempoStack) field.ErrorList {
	observabilityBase := field.NewPath("spec").Child("observability")

	metricsBase := observabilityBase.Child("metrics")
	if tempo.Spec.Observability.Metrics.CreateServiceMonitors && !v.ctrlConfig.Gates.PrometheusOperator {
		return field.ErrorList{
			field.Invalid(metricsBase.Child("createServiceMonitors"), tempo.Spec.Observability.Metrics.CreateServiceMonitors,
				"the prometheusOperator feature gate must be enabled to create ServiceMonitors for Tempo components",
			)}
	}

	if tempo.Spec.Observability.Metrics.CreatePrometheusRules && !v.ctrlConfig.Gates.PrometheusOperator {
		return field.ErrorList{
			field.Invalid(metricsBase.Child("createPrometheusRules"), tempo.Spec.Observability.Metrics.CreatePrometheusRules,
				"the prometheusOperator feature gate must be enabled to create PrometheusRules for Tempo components",
			)}
	}

	if tempo.Spec.Observability.Metrics.CreatePrometheusRules && !tempo.Spec.Observability.Metrics.CreateServiceMonitors {
		return field.ErrorList{
			field.Invalid(metricsBase.Child("createPrometheusRules"), tempo.Spec.Observability.Metrics.CreatePrometheusRules,
				"the Prometheus rules alert based on collected metrics, therefore the createServiceMonitors feature must be enabled when enabling the createPrometheusRules feature",
			)}
	}

	tracingBase := observabilityBase.Child("tracing")
	if tempo.Spec.Observability.Tracing.SamplingFraction != "" {
		if _, err := strconv.ParseFloat(tempo.Spec.Observability.Tracing.SamplingFraction, 64); err != nil {
			return field.ErrorList{
				field.Invalid(
					tracingBase.Child("sampling_fraction"),
					tempo.Spec.Observability.Tracing.SamplingFraction,
					err.Error(),
				)}
		}
	}

	if tempo.Spec.Observability.Tracing.JaegerAgentEndpoint != "" {
		_, _, err := net.SplitHostPort(tempo.Spec.Observability.Tracing.JaegerAgentEndpoint)
		if err != nil {
			return field.ErrorList{
				field.Invalid(
					tracingBase.Child("jaeger_agent_endpoint"),
					tempo.Spec.Observability.Tracing.JaegerAgentEndpoint,
					err.Error(),
				)}
		}
	}

	grafanaBase := observabilityBase.Child("grafana")
	if tempo.Spec.Observability.Grafana.CreateDatasource && !v.ctrlConfig.Gates.GrafanaOperator {
		return field.ErrorList{
			field.Invalid(grafanaBase.Child("createDatasource"), tempo.Spec.Observability.Grafana.CreateDatasource,
				"the grafanaOperator feature gate must be enabled to create a Datasource for Tempo",
			)}
	}

	if tempo.Spec.Observability.Grafana.CreateDatasource && tempo.Spec.Template.Gateway.Enabled {
		return field.ErrorList{field.Invalid(
			grafanaBase.Child("createDatasource"),
			tempo.Spec.Observability.Grafana.CreateDatasource,
			"creating a data source for Tempo is not support if the gateway is enabled",
		)}
	}

	return nil
}

func (v *validator) validateTenantConfigs(tempo v1alpha1.TempoStack) field.ErrorList {
	if err := ValidateTenantConfigs(tempo.Spec.Tenants, tempo.Spec.Template.Gateway.Enabled); err != nil {
		return field.ErrorList{
			field.Invalid(
				field.NewPath("spec").Child("template").Child("tenants"),
				tempo.Spec.Template.Gateway.Enabled,
				err.Error(),
			)}
	}
	return nil
}

func (v *validator) validateDeprecatedFields(tempo v1alpha1.TempoStack) field.ErrorList {
	if tempo.Spec.LimitSpec.Global.Query.MaxSearchBytesPerTrace != nil {
		return field.ErrorList{
			field.Invalid(
				field.NewPath("spec").Child("limits").Child("global").Child("query").Child("maxSearchBytesPerTrace"),
				tempo.Spec.LimitSpec.Global.Query.MaxSearchBytesPerTrace,
				"this field is deprecated and must be unset",
			)}
	}
	for tenant, limits := range tempo.Spec.LimitSpec.PerTenant {
		if limits.Query.MaxSearchBytesPerTrace != nil {
			return field.ErrorList{
				field.Invalid(
					field.NewPath("spec").Child("limits").Child("perTenant").Key(tenant).Child("query").Child("maxSearchBytesPerTrace"),
					limits.Query.MaxSearchBytesPerTrace,
					"this field is deprecated and must be unset",
				)}
		}
	}

	return nil
}

func (v *validator) validateReceiverTLS(tempo v1alpha1.TempoStack) field.ErrorList {
	spec := tempo.Spec.Template.Distributor.TLS
	if spec.Enabled && !v.ctrlConfig.Gates.OpenShift.ServingCertsService {
		if spec.Cert == "" {
			return field.ErrorList{
				field.Invalid(
					field.NewPath("spec").Child("template").Child("distributor").Child("tls").Child("cert"),
					spec.Cert,
					"need to specify cert secret name",
				)}
		}
	}
	return nil
}

func (v *validator) validateSize(tempo v1alpha1.TempoStack) field.ErrorList {
	if tempo.Spec.Size == "" {
		return nil
	}

	if slices.Contains(manifestutils.ValidSizes, tempo.Spec.Size) {
		return nil
	}

	return field.ErrorList{
		field.Invalid(
			field.NewPath("spec").Child("size"),
			tempo.Spec.Size,
			fmt.Sprintf("invalid size %q, must be one of: %s", tempo.Spec.Size, manifestutils.ValidSizesString()),
		),
	}
}

func (v *validator) validateMetricsGenerator(tempo v1alpha1.TempoStack) field.ErrorList {
	if !tempo.Spec.Template.MetricsGenerator.Enabled {
		return nil
	}

	if len(tempo.Spec.Template.MetricsGenerator.RemoteWriteURLs) == 0 {
		return field.ErrorList{
			field.Required(field.NewPath("spec", "template", "metricsGenerator", "remoteWriteURLs"), "at least one remote write URL is required when the metrics-generator is enabled"),
		}
	}

	return nil
}

func (v *validator) validateConflictWithMonolithic(ctx context.Context, tempo *v1alpha1.TempoStack) field.ErrorList {
	return validateTempoNameConflict(func() error {
		monolithic := &v1alpha1.TempoMonolithic{}
		return v.client.Get(ctx, types.NamespacedName{Namespace: tempo.Namespace, Name: tempo.Name}, monolithic)
	},
		tempo.Name,
		"TempoStack", "TempoMonolithic",
	)
}

func (v *validator) validate(ctx context.Context, tempo *v1alpha1.TempoStack) (admission.Warnings, error) {
	log := ctrl.LoggerFrom(ctx).WithName("tempostack-webhook")
	log.V(1).Info("running validating webhook", "name", tempo.Name)

	allWarnings := admission.Warnings{}
	allErrors := field.ErrorList{}
	addValidationResults := func(w admission.Warnings, e field.ErrorList) {
		allWarnings = append(allWarnings, w...)
		allErrors = append(allErrors, e...)
	}

	allErrors = append(allErrors, validateName(tempo.Name)...)
	allErrors = append(allErrors, v.validatePodOverrides(ctx, *tempo)...)
	allErrors = append(allErrors, v.validateServiceAccount(ctx, *tempo)...)
	addValidationResults(v.validateStorage(ctx, *tempo))

	if tempo.Spec.ExtraConfig != nil && len(tempo.Spec.ExtraConfig.Tempo.Raw) > 0 {
		allWarnings = append(allWarnings, admission.Warnings{
			"override tempo configuration could potentially break the stack, use it carefully",
		}...)

	}

	allErrors = append(allErrors, v.validateSize(*tempo)...)

	// Warn if both size and resources.total are specified (size takes precedence)
	if tempo.Spec.Size != "" && tempo.Spec.Resources.Total != nil {
		allWarnings = append(allWarnings, admission.Warnings{
			"both spec.size and spec.resources.total are specified; spec.size takes precedence for resource allocation",
		}...)
	}

	allErrors = append(allErrors, v.validateReplicationFactor(*tempo)...)
	allErrors = append(allErrors, v.validateReplicationZones(*tempo)...)
	allErrors = append(allErrors, v.validateQueryFrontend(*tempo)...)
	allWarnings = append(allWarnings, v.validateJaegerQueryDeprecation(*tempo)...)
	addValidationResults(v.validateGateway(ctx, *tempo))
	allErrors = append(allErrors, v.validateTenantConfigs(*tempo)...)
	allErrors = append(allErrors, v.validateObservability(*tempo)...)
	allErrors = append(allErrors, v.validateDeprecatedFields(*tempo)...)
	allErrors = append(allErrors, v.validateReceiverTLS(*tempo)...)
	allErrors = append(allErrors, v.validateMetricsGenerator(*tempo)...)
	allErrors = append(allErrors, v.validateConflictWithMonolithic(ctx, tempo)...)

	if len(allErrors) == 0 {
		return allWarnings, nil
	}
	return allWarnings, apierrors.NewInvalid(tempo.GroupVersionKind().GroupKind(), tempo.Name, allErrors)
}

func validateTenantsOICD(spec *v1alpha1.TenantsSpec) error {
	for _, authSpec := range spec.Authentication {
		if authSpec.OIDC == nil {
			return fmt.Errorf("spec.tenants.authorization.oidc is required for each tenant in static mode")
		}
	}
	return nil
}

// ValidateTenantConfigs validates the tenants mode specification.
func ValidateTenantConfigs(tenants *v1alpha1.TenantsSpec, gatewayEnabled bool) error {
	if tenants == nil {
		return nil
	}

	if tenants.Mode == v1alpha1.ModeStatic {
		// If the static mode is combined with the gateway, we will need the following fields
		// otherwise this will just enable tempo multitenancy without the gateway
		if gatewayEnabled {
			if tenants.Authentication == nil {
				return fmt.Errorf("spec.tenants.authentication is required in static mode")
			}

			if tenants.Authorization == nil {
				return fmt.Errorf("spec.tenants.authorization is required in static mode")
			}

			if tenants.Authorization.Roles == nil {
				return fmt.Errorf("spec.tenants.authorization.roles is required in static mode")
			}

			if tenants.Authorization.RoleBindings == nil {
				return fmt.Errorf("spec.tenants.authorization.roleBindings is required in static mode")
			}
			return validateTenantsOICD(tenants)
		}
	} else if tenants.Mode == v1alpha1.ModeOpenShift {
		if !gatewayEnabled {
			return fmt.Errorf("openshift mode requires gateway enabled")
		}
		if tenants.Authorization != nil {
			return fmt.Errorf("spec.tenants.authorization should not be defined in openshift mode")
		}
		for _, auth := range tenants.Authentication {
			if auth.OIDC != nil {
				return fmt.Errorf("spec.tenants.authentication.oidc should not be defined in openshift mode")
			}
		}
	}
	return nil
}
