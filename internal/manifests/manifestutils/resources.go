package manifestutils

import (
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/grafana-community/tempo-operator/api/tempo/v1alpha1"
)

const requestsPercentage = 0.3

type componentResource struct {
	memory float32
	cpu    float32
}

var (
	resourcesMapNoGateway = map[string]componentResource{
		"distributor":     {cpu: 0.27, memory: 0.12},
		"ingester":        {cpu: 0.38, memory: 0.5},
		"compactor":       {cpu: 0.16, memory: 0.18},
		"querier":         {cpu: 0.1, memory: 0.15},
		"query-frontend":  {cpu: 0.045, memory: 0.025},
		"jaeger-frontend": {cpu: 0.045, memory: 0.025},
	}

	resourcesMapNoGatewayWithProxy = map[string]componentResource{
		"distributor":          {cpu: 0.27, memory: 0.12},
		"ingester":             {cpu: 0.38, memory: 0.5},
		"compactor":            {cpu: 0.16, memory: 0.18},
		"querier":              {cpu: 0.1, memory: 0.15},
		"query-frontend":       {cpu: 0.045, memory: 0.025},
		"query-frontend-proxy": {cpu: 0.01, memory: 0.01},
		"jaeger-frontend":      {cpu: 0.035, memory: 0.015},
	}

	resourcesMapWithGateway = map[string]componentResource{
		"distributor":       {cpu: 0.26, memory: 0.11},
		"ingester":          {cpu: 0.36, memory: 0.49},
		"compactor":         {cpu: 0.15, memory: 0.17},
		"querier":           {cpu: 0.09, memory: 0.14},
		"query-frontend":    {cpu: 0.04, memory: 0.02},
		"jaeger-frontend":   {cpu: 0.04, memory: 0.02},
		"gateway":           {cpu: 0.04, memory: 0.03},
		"tempo-gateway-opa": {cpu: 0.02, memory: 0.02},
	}
)

// Resources calculates the resource requirements of a specific component.
// Resolution priority (component overrides are checked by callers before calling this function):
// 1. spec.size - t-shirt size profile
// 2. spec.resources.total - percentage-based calculation
// 3. No resources applied.
func Resources(tempo v1alpha1.TempoStack, component string, replicas *int32) corev1.ResourceRequirements {
	// Use size-based resources if specified (SizeDemo intentionally returns empty)
	if tempo.Spec.Size != "" {
		return ResourcesForComponent(tempo.Spec.Size, component)
	}

	// Fall back to percentage-based calculation from spec.resources.total
	resourcesMap := resourcesMapNoGateway
	if tempo.Spec.Template.Gateway.Enabled {
		resourcesMap = resourcesMapWithGateway
	}

	auth := tempo.Spec.Template.QueryFrontend.JaegerQuery.Authentication

	if auth != nil && auth.Enabled {
		resourcesMap = resourcesMapNoGatewayWithProxy
	}

	componentResources, ok := resourcesMap[component]
	if tempo.Spec.Resources.Total == nil || !ok {
		return corev1.ResourceRequirements{}
	}
	resources := corev1.ResourceRequirements{}
	totalCpu, ok := tempo.Spec.Resources.Total.Limits[corev1.ResourceCPU]
	if ok {
		totalCpuInt := totalCpu.MilliValue()
		cpu := float32(totalCpuInt) * componentResources.cpu
		if replicas != nil && *replicas > 1 {
			cpu /= float32(*replicas)
		}

		resources.Limits = corev1.ResourceList{
			corev1.ResourceCPU: *resource.NewMilliQuantity(int64(cpu), resource.BinarySI),
		}
		resources.Requests = corev1.ResourceList{
			corev1.ResourceCPU: *resource.NewMilliQuantity(int64(cpu*requestsPercentage), resource.BinarySI),
		}
	}

	totalMemory, ok := tempo.Spec.Resources.Total.Limits[corev1.ResourceMemory]
	if ok {
		if resources.Limits == nil {
			resources.Limits = corev1.ResourceList{}
		}
		if resources.Requests == nil {
			resources.Requests = corev1.ResourceList{}
		}
		totalMemoryInt := totalMemory.Value()
		mem := float32(totalMemoryInt) * componentResources.memory
		if replicas != nil && *replicas > 1 {
			mem /= float32(*replicas)
		}
		resources.Limits[corev1.ResourceMemory] = *resource.NewQuantity(int64(mem), resource.BinarySI)
		resources.Requests[corev1.ResourceMemory] = *resource.NewQuantity(int64(mem*0.3), resource.BinarySI)
	}
	return resources
}
