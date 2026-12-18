package vspherecontroller

import (
	"fmt"
	"sort"
	"strings"

	ocpv1 "github.com/openshift/api/config/v1"
	"github.com/openshift/api/features"
	"github.com/openshift/vmware-vsphere-csi-driver-operator/pkg/operator/vclib"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	cpvconfig "k8s.io/cloud-provider-vsphere/pkg/common/config"
	"k8s.io/klog/v2"
	legacy "k8s.io/legacy-cloud-providers/vsphere"
)

// assistedVCenterPlaceholder is the hostname Assisted embeds in raw cloud config
// before day-2 Infrastructure updates supply the real vCenter.
const assistedVCenterPlaceholder = "vcenterplaceholder"

// loadCloudConfig loads the effective vSphere cloud config.
//
// When VSphereMultiVCenterDay2 is disabled, the raw openshift-config ConfigMap is used
// (preserving gate-off behavior even if a managed ConfigMap is present).
//
// When the gate is enabled, the managed openshift-config-managed/kube-cloud-config is
// preferred for the vCenter set. Raw config may still supply selective Workspace and TLS
// fields that the managed YAML omits. A present but unusable managed ConfigMap is a
// retryable error; only NotFound falls back to raw when that raw config is usable.
func (c *VSphereController) loadCloudConfig(infra *ocpv1.Infrastructure) (*vclib.VSphereConfig, error) {
	if c.featureGates == nil || !c.featureGates.Enabled(features.FeatureGateVSphereMultiVCenterDay2) {
		klog.V(2).Infof("loading cloud config from %s (VSphereMultiVCenterDay2 disabled)", cloudConfigNamespace)
		return c.loadRawCloudConfig(infra)
	}

	managedCFG, err := c.loadManagedCloudConfig()
	switch {
	case errors.IsNotFound(err):
		klog.V(2).Infof("managed cloud config %s/%s not found; falling back to %s",
			managedCloudConfigNamespace, managedCloudConfigMapName, cloudConfigNamespace)
		rawCFG, rawErr := c.loadRawCloudConfig(infra)
		if rawErr != nil {
			return nil, rawErr
		}
		if err := validateConfigForInfra(rawCFG, infra); err != nil {
			return nil, fmt.Errorf("managed cloud config %s/%s not found and raw config is not usable for current Infrastructure: %w",
				managedCloudConfigNamespace, managedCloudConfigMapName, err)
		}
		return rawCFG, nil
	case err != nil:
		return nil, err
	}

	if err := validateConfigForInfra(managedCFG, infra); err != nil {
		return nil, fmt.Errorf("managed cloud config %s/%s key %q is not usable for current Infrastructure: %w",
			managedCloudConfigNamespace, managedCloudConfigMapName, managedCloudConfigKey, err)
	}

	rawCFG, rawErr := c.loadRawCloudConfig(infra)
	if rawErr != nil {
		if errors.IsNotFound(rawErr) {
			klog.V(2).Infof("raw cloud config unavailable; using managed config without Workspace/TLS merge: %v", rawErr)
			return managedCFG, nil
		}
		klog.V(2).Infof("raw cloud config unreadable; using managed config without Workspace/TLS merge: %v", rawErr)
		return managedCFG, nil
	}

	mergeWorkspaceAndTLSFromRaw(managedCFG, rawCFG, infra)
	klog.V(2).Infof("loaded cloud config from %s/%s with selective merge from %s",
		managedCloudConfigNamespace, managedCloudConfigMapName, cloudConfigNamespace)
	return managedCFG, nil
}

func (c *VSphereController) loadManagedCloudConfig() (*vclib.VSphereConfig, error) {
	cloudConfigMap, err := c.configMapFromNamespace(managedCloudConfigNamespace).Get(managedCloudConfigMapName)
	if err != nil {
		return nil, err
	}
	cfgString, ok := cloudConfigMap.Data[managedCloudConfigKey]
	if !ok || cfgString == "" {
		return nil, fmt.Errorf("managed cloud config %s/%s does not contain key %q",
			managedCloudConfigNamespace, managedCloudConfigMapName, managedCloudConfigKey)
	}
	config := &vclib.VSphereConfig{}
	if err := config.LoadConfig(cfgString); err != nil {
		return nil, fmt.Errorf("failed to parse managed cloud config %s/%s key %q: %w",
			managedCloudConfigNamespace, managedCloudConfigMapName, managedCloudConfigKey, err)
	}
	return config, nil
}

func (c *VSphereController) loadRawCloudConfig(infra *ocpv1.Infrastructure) (*vclib.VSphereConfig, error) {
	cloudConfig := infra.Spec.CloudConfig
	cloudConfigMap, err := c.configMapFromNamespace(cloudConfigNamespace).Get(cloudConfig.Name)
	if err != nil {
		return nil, fmt.Errorf("failed to get cloud config %s/%s: %w", cloudConfigNamespace, cloudConfig.Name, err)
	}

	cfgString, ok := cloudConfigMap.Data[infra.Spec.CloudConfig.Key]
	if !ok {
		return nil, fmt.Errorf("cloud config %s/%s does not contain key %q", cloudConfigNamespace, cloudConfig.Name, cloudConfig.Key)
	}

	config := &vclib.VSphereConfig{}
	if err := config.LoadConfig(cfgString); err != nil {
		return nil, err
	}
	return config, nil
}

func (c *VSphereController) configMapFromNamespace(namespace string) interface {
	Get(name string) (*corev1.ConfigMap, error)
} {
	return c.apiClients.KubeInformers.InformersFor(namespace).Core().V1().ConfigMaps().Lister().ConfigMaps(namespace)
}

// validateConfigForInfra ensures the parsed config vCenter set matches Infrastructure.
// When Infra lists vCenters, every Infra server must be present (by map key or VCenterIP),
// map key/server identity must agree, datacenters must cover Infra, and no extra config
// entries are allowed (stale extras would still be rendered into the CSI secret).
func validateConfigForInfra(cfg *vclib.VSphereConfig, infra *ocpv1.Infrastructure) error {
	if cfg == nil || cfg.Config == nil {
		return fmt.Errorf("cloud config is empty")
	}
	infraVCenters := infraVCenterSpecs(infra)
	if len(infraVCenters) == 0 {
		if len(cfg.Config.VirtualCenter) == 0 {
			return fmt.Errorf("cloud config has no vCenter entries")
		}
		return nil
	}

	infraServers := make(map[string]struct{}, len(infraVCenters))
	for _, spec := range infraVCenters {
		infraServers[spec.Server] = struct{}{}
	}
	// Reject map keys that name an Infra server but whose server field points
	// elsewhere. Those collisions can route one server's credentials to another
	// host via key-first connection lookup. Tenant-reference keys (key not an
	// Infra server) remain valid.
	for key, vc := range cfg.Config.VirtualCenter {
		identity := virtualCenterServerIdentity(key, vc)
		if identity != key {
			if _, ok := infraServers[key]; ok {
				return fmt.Errorf("vcenter map key %q has mismatched server %q in cloud config", key, identity)
			}
		}
	}

	matchedKeys := make(map[string]struct{}, len(infraVCenters))
	matchedServers := make(map[string]struct{}, len(infraVCenters))
	for _, spec := range infraVCenters {
		vc, key, ok := findVirtualCenter(cfg, spec.Server)
		if !ok {
			return fmt.Errorf("vcenter %q not found in cloud config", spec.Server)
		}
		matchedKeys[key] = struct{}{}
		matchedServers[spec.Server] = struct{}{}
		if vc.VCenterIP != "" && vc.VCenterIP != spec.Server {
			return fmt.Errorf("vcenter %q has mismatched server %q in cloud config", spec.Server, vc.VCenterIP)
		}
		if err := validateDatacenterCoverage(spec, vc); err != nil {
			return err
		}
	}
	for key, vc := range cfg.Config.VirtualCenter {
		if _, ok := matchedKeys[key]; ok {
			// A single tenant-reference (or key==server) entry already matched this Infra server.
			continue
		}
		identity := virtualCenterServerIdentity(key, vc)
		if _, ok := matchedServers[identity]; ok {
			return fmt.Errorf("cloud config has additional vcenter entry %q for already matched server %q", key, identity)
		}
		return fmt.Errorf("cloud config has unexpected vcenter %q not present in Infrastructure", key)
	}
	return nil
}

func validateDatacenterCoverage(spec ocpv1.VSpherePlatformVCenterSpec, vc *cpvconfig.VirtualCenterConfig) error {
	if len(spec.Datacenters) == 0 || vc == nil {
		return nil
	}
	configured := splitCSV(vc.Datacenters)
	configuredSet := make(map[string]struct{}, len(configured))
	for _, dc := range configured {
		configuredSet[dc] = struct{}{}
	}
	for _, required := range spec.Datacenters {
		if required == "" {
			continue
		}
		if _, ok := configuredSet[required]; !ok {
			return fmt.Errorf("vcenter %q cloud config missing datacenter %q required by Infrastructure", spec.Server, required)
		}
	}
	return nil
}

func splitCSV(value string) []string {
	if value == "" {
		return nil
	}
	parts := strings.Split(value, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

// findVirtualCenter locates a VirtualCenter entry whose server identity matches server.
// Map-key hits are accepted only when virtualCenterServerIdentity agrees, so a key that
// names one host but whose server field points elsewhere is not treated as that host.
// Tenant-reference keys (key != server) still match via VCenterIP identity.
// When multiple entries share the same identity, the match is chosen in sorted key
// order so TLS overlay selection is deterministic across reconciles.
func findVirtualCenter(cfg *vclib.VSphereConfig, server string) (*cpvconfig.VirtualCenterConfig, string, bool) {
	if cfg == nil || cfg.Config == nil || server == "" {
		return nil, "", false
	}
	if vc, ok := cfg.Config.VirtualCenter[server]; ok && vc != nil {
		if virtualCenterServerIdentity(server, vc) == server {
			return vc, server, true
		}
	}
	keys := make([]string, 0, len(cfg.Config.VirtualCenter))
	for key := range cfg.Config.VirtualCenter {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		vc := cfg.Config.VirtualCenter[key]
		if vc == nil {
			continue
		}
		if virtualCenterServerIdentity(key, vc) == server {
			return vc, key, true
		}
	}
	return nil, "", false
}

// virtualCenterServerIdentity returns the server hostname for a VirtualCenter map entry.
func virtualCenterServerIdentity(key string, vc *cpvconfig.VirtualCenterConfig) string {
	if vc != nil && vc.VCenterIP != "" {
		return vc.VCenterIP
	}
	return key
}

func infraVCenterServers(infra *ocpv1.Infrastructure) []string {
	specs := infraVCenterSpecs(infra)
	servers := make([]string, 0, len(specs))
	for _, spec := range specs {
		servers = append(servers, spec.Server)
	}
	return servers
}

func infraVCenterSpecs(infra *ocpv1.Infrastructure) []ocpv1.VSpherePlatformVCenterSpec {
	if infra == nil || infra.Spec.PlatformSpec.VSphere == nil {
		return nil
	}
	var specs []ocpv1.VSpherePlatformVCenterSpec
	for _, vc := range infra.Spec.PlatformSpec.VSphere.VCenters {
		if vc.Server != "" {
			specs = append(specs, vc)
		}
	}
	return specs
}

// mergeWorkspaceAndTLSFromRaw carries selective fields from raw INI that managed YAML drops.
// It never unions raw VirtualCenter entries into the managed map.
func mergeWorkspaceAndTLSFromRaw(managed, raw *vclib.VSphereConfig, infra *ocpv1.Infrastructure) {
	if managed == nil || managed.Config == nil || raw == nil {
		return
	}

	if raw.LegacyConfig != nil {
		// Workspace is single-valued; only attach when we can associate it with exactly one server.
		if selectedServer := selectedWorkspaceServer(managed, infra); selectedServer != "" {
			managed.LegacyConfig = selectiveLegacyWorkspace(raw.LegacyConfig, selectedServer)
		}
	}

	mergeTLSFromRaw(managed, raw)
}

func selectedWorkspaceServer(managed *vclib.VSphereConfig, infra *ocpv1.Infrastructure) string {
	servers := infraVCenterServers(infra)
	if len(servers) == 1 {
		return servers[0]
	}
	if len(servers) > 1 {
		// Multi-vCenter: do not remap Workspace onto an arbitrary first server.
		return ""
	}
	if managed.Config == nil || len(managed.Config.VirtualCenter) != 1 {
		return ""
	}
	for key, vc := range managed.Config.VirtualCenter {
		if vc != nil && vc.VCenterIP != "" {
			return vc.VCenterIP
		}
		return key
	}
	return ""
}

// selectiveLegacyWorkspace copies only Workspace fields and associates them with the
// selected real server. It does not copy the legacy VirtualCenter map (which may still
// contain placeholder hostnames).
func selectiveLegacyWorkspace(rawLegacy *legacy.VSphereConfig, selectedServer string) *legacy.VSphereConfig {
	if rawLegacy == nil {
		return nil
	}
	out := &legacy.VSphereConfig{}
	out.Workspace = rawLegacy.Workspace
	if selectedServer != "" {
		out.Workspace.VCenterIP = selectedServer
	}
	return out
}

func mergeTLSFromRaw(managed, raw *vclib.VSphereConfig) {
	if raw.Config == nil || managed.Config == nil {
		return
	}

	rawKeys := virtualCenterKeys(raw)
	managedKeys := virtualCenterKeys(managed)

	for _, managedKey := range managedKeys {
		managedVC := managed.Config.VirtualCenter[managedKey]
		if managedVC == nil {
			continue
		}
		identity := virtualCenterServerIdentity(managedKey, managedVC)
		// Exact-host trust merge only for the same server identity (key or VCenterIP).
		// Never treat placeholder identities as an exact-host match.
		if isAssistedPlaceholderKey(managedKey, managedVC) || identity == assistedVCenterPlaceholder {
			continue
		}
		rawVC, rawKey, ok := findVirtualCenter(raw, identity)
		if !ok || rawVC == nil {
			continue
		}
		if isAssistedPlaceholderKey(rawKey, rawVC) {
			continue
		}
		// Keep managed InsecureFlag; only merge CA/thumbprint for the matching server.
		applyExactHostTLS(managedVC, rawVC, raw.Config.Global.CAFile, raw.Config.Global.Thumbprint)
	}

	// Assisted-style one-placeholder -> one-real-host transition only.
	// Do not remap TLS between two unrelated real hostnames.
	if len(rawKeys) == 1 && len(managedKeys) == 1 && rawKeys[0] != managedKeys[0] {
		rawVC := raw.Config.VirtualCenter[rawKeys[0]]
		if !isAssistedPlaceholderKey(rawKeys[0], rawVC) {
			return
		}
		managedVC := managed.Config.VirtualCenter[managedKeys[0]]
		if rawVC != nil && managedVC != nil {
			applyPlaceholderTLS(managedVC, rawVC, raw.Config.Global.CAFile, raw.Config.Global.Thumbprint)
		}
	}
}

func isAssistedPlaceholderKey(key string, vc *cpvconfig.VirtualCenterConfig) bool {
	if key == assistedVCenterPlaceholder {
		return true
	}
	return vc != nil && vc.VCenterIP == assistedVCenterPlaceholder
}

// applyExactHostTLS merges CA/thumbprint from a raw vCenter entry with the same hostname.
// Managed InsecureFlag is left unchanged — INI often inherits Global insecure onto the VC
// entry, which would incorrectly overwrite managed insecureFlag:false.
func applyExactHostTLS(dst, src *cpvconfig.VirtualCenterConfig, globalCAFile, globalThumbprint string) {
	applyCAAndThumbprint(dst, src, globalCAFile, globalThumbprint)
}

// applyPlaceholderTLS transfers CA/thumbprint for the Assisted one-placeholder ->
// one-real-host case. Managed InsecureFlag is preserved: raw Global insecure must
// not disable certificate verification for an explicitly secure managed vCenter.
// CA/thumbprint from the placeholder (or Global) still overlay as before.
func applyPlaceholderTLS(dst, src *cpvconfig.VirtualCenterConfig, globalCAFile, globalThumbprint string) {
	applyCAAndThumbprint(dst, src, globalCAFile, globalThumbprint)
}

func applyCAAndThumbprint(dst, src *cpvconfig.VirtualCenterConfig, globalCAFile, globalThumbprint string) {
	if src.CAFile != "" {
		dst.CAFile = src.CAFile
	} else if globalCAFile != "" && dst.CAFile == "" {
		dst.CAFile = globalCAFile
	}
	if src.Thumbprint != "" {
		dst.Thumbprint = src.Thumbprint
	} else if globalThumbprint != "" && dst.Thumbprint == "" {
		dst.Thumbprint = globalThumbprint
	}
}

func virtualCenterKeys(cfg *vclib.VSphereConfig) []string {
	if cfg == nil || cfg.Config == nil {
		return nil
	}
	keys := make([]string, 0, len(cfg.Config.VirtualCenter))
	for k := range cfg.Config.VirtualCenter {
		keys = append(keys, k)
	}
	return keys
}
