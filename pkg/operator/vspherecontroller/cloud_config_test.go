package vspherecontroller

import (
	"strings"
	"testing"

	configv1 "github.com/openshift/api/config/v1"
	"github.com/openshift/api/features"
	"github.com/openshift/library-go/pkg/operator/configobserver/featuregates"
	"github.com/openshift/vmware-vsphere-csi-driver-operator/pkg/operator/testlib"
	"github.com/openshift/vmware-vsphere-csi-driver-operator/pkg/operator/vclib"
	"k8s.io/apimachinery/pkg/runtime"
)

const testRealVCenter = "vcenter.ci.example.com"

func TestLoadCloudConfigPrefersManaged(t *testing.T) {
	infra := testlib.GetInfraWithVCenter(testRealVCenter)
	objects := []runtime.Object{
		testlib.GetPlaceholderCloudConfigMap(),
		testlib.GetManagedKubeCloudConfigMap(testRealVCenter, "Datacenter"),
		testlib.GetSecretForVCenter(testRealVCenter),
	}
	commonAPIClient := testlib.NewFakeClients(objects, testlib.MakeFakeDriverInstance(), infra)
	stopCh := make(chan struct{})
	defer close(stopCh)
	testlib.StartFakeInformer(commonAPIClient, stopCh)
	err := testlib.AddInitialObjects(objects, commonAPIClient)
	if err != nil {
		t.Fatalf("failed to add objects: %v", err)
	}
	testlib.WaitForSync(commonAPIClient, stopCh)

	gates := featuregates.NewFeatureGate(
		[]configv1.FeatureGateName{features.FeatureGateVSphereMultiVCenterDay2},
		nil,
	)
	ctrl := newVsphereControllerWithGates(commonAPIClient, gates)

	cfg, err := ctrl.loadCloudConfig(infra)
	if err != nil {
		t.Fatalf("loadCloudConfig failed: %v", err)
	}
	if _, err := cfg.GetVCenterHostname(testRealVCenter); err != nil {
		t.Fatalf("expected real vCenter in loaded config: %v", err)
	}
	if _, err := cfg.GetVCenterHostname("vcenterplaceholder"); err == nil {
		t.Fatalf("placeholder vCenter should not be present in preferred config")
	}
	if cfg.LegacyConfig == nil {
		t.Fatalf("expected selective LegacyConfig Workspace merge from raw")
	}
	if got := cfg.LegacyConfig.Workspace.DefaultDatastore; got != "LocalDS_0" {
		t.Fatalf("expected Workspace default datastore LocalDS_0, got %q", got)
	}
	if got := cfg.LegacyConfig.Workspace.VCenterIP; got != testRealVCenter {
		t.Fatalf("expected Workspace server remapped to %q, got %q", testRealVCenter, got)
	}
	insecure, err := cfg.IsInsecure(testRealVCenter)
	if err != nil {
		t.Fatalf("IsInsecure: %v", err)
	}
	if insecure {
		t.Fatalf("placeholder TLS merge must keep managed insecureFlag:false despite raw Global insecure")
	}

	conn, err := vclib.NewVSphereConnection("user", "pass", testRealVCenter, cfg)
	if err != nil {
		t.Fatalf("NewVSphereConnection failed: %v", err)
	}
	if conn.Hostname != testRealVCenter {
		t.Fatalf("expected connection hostname %q, got %q", testRealVCenter, conn.Hostname)
	}
}

func TestLoadCloudConfigGateOffUsesRawEvenIfManagedPresent(t *testing.T) {
	infra := testlib.GetInfraWithVCenter(testRealVCenter)
	objects := []runtime.Object{
		testlib.GetPlaceholderCloudConfigMap(),
		testlib.GetManagedKubeCloudConfigMap(testRealVCenter, "Datacenter"),
		testlib.GetSecretForVCenter(testRealVCenter),
	}
	commonAPIClient := testlib.NewFakeClients(objects, testlib.MakeFakeDriverInstance(), infra)
	stopCh := make(chan struct{})
	defer close(stopCh)
	testlib.StartFakeInformer(commonAPIClient, stopCh)
	if err := testlib.AddInitialObjects(objects, commonAPIClient); err != nil {
		t.Fatalf("failed to add objects: %v", err)
	}
	testlib.WaitForSync(commonAPIClient, stopCh)

	gates := featuregates.NewFeatureGate(nil, []configv1.FeatureGateName{features.FeatureGateVSphereMultiVCenterDay2})
	ctrl := newVsphereControllerWithGates(commonAPIClient, gates)

	cfg, err := ctrl.loadCloudConfig(infra)
	if err != nil {
		t.Fatalf("loadCloudConfig failed: %v", err)
	}
	if _, err := cfg.GetVCenterHostname("vcenterplaceholder"); err != nil {
		t.Fatalf("gate-off should use raw placeholder config: %v", err)
	}
}

func TestLoadCloudConfigManagedMissingFallsBackToRaw(t *testing.T) {
	// Infra with no VCenters so placeholder-only raw remains usable.
	infra := testlib.GetInfraObject()
	objects := []runtime.Object{
		testlib.GetConfigMap(),
		testlib.GetSecret(),
	}
	commonAPIClient := testlib.NewFakeClients(objects, testlib.MakeFakeDriverInstance(), infra)
	stopCh := make(chan struct{})
	defer close(stopCh)
	testlib.StartFakeInformer(commonAPIClient, stopCh)
	if err := testlib.AddInitialObjects(objects, commonAPIClient); err != nil {
		t.Fatalf("failed to add objects: %v", err)
	}
	testlib.WaitForSync(commonAPIClient, stopCh)

	gates := featuregates.NewFeatureGate(
		[]configv1.FeatureGateName{features.FeatureGateVSphereMultiVCenterDay2},
		nil,
	)
	ctrl := newVsphereControllerWithGates(commonAPIClient, gates)

	cfg, err := ctrl.loadCloudConfig(infra)
	if err != nil {
		t.Fatalf("expected raw fallback, got error: %v", err)
	}
	if _, err := cfg.GetVCenterHostname("dc0"); err != nil {
		t.Fatalf("expected raw VirtualCenter dc0: %v", err)
	}
}

func TestLoadCloudConfigStaleManagedIsError(t *testing.T) {
	infra := testlib.GetInfraWithVCenter(testRealVCenter)
	staleManaged := testlib.GetManagedKubeCloudConfigMap("other.example.com", "Datacenter")
	objects := []runtime.Object{
		testlib.GetPlaceholderCloudConfigMap(),
		staleManaged,
		testlib.GetSecretForVCenter(testRealVCenter),
	}
	commonAPIClient := testlib.NewFakeClients(objects, testlib.MakeFakeDriverInstance(), infra)
	stopCh := make(chan struct{})
	defer close(stopCh)
	testlib.StartFakeInformer(commonAPIClient, stopCh)
	if err := testlib.AddInitialObjects(objects, commonAPIClient); err != nil {
		t.Fatalf("failed to add objects: %v", err)
	}
	testlib.WaitForSync(commonAPIClient, stopCh)

	gates := featuregates.NewFeatureGate(
		[]configv1.FeatureGateName{features.FeatureGateVSphereMultiVCenterDay2},
		nil,
	)
	ctrl := newVsphereControllerWithGates(commonAPIClient, gates)

	_, err := ctrl.loadCloudConfig(infra)
	if err == nil {
		t.Fatalf("expected error for stale managed config")
	}
	if !strings.Contains(err.Error(), managedCloudConfigMapName) {
		t.Fatalf("expected managed config named in error, got: %v", err)
	}
}

func TestApplyClusterCSIDriverChangeUsesManagedVCenters(t *testing.T) {
	infra := testlib.GetInfraWithVCenter(testRealVCenter)
	objects := []runtime.Object{
		testlib.GetPlaceholderCloudConfigMap(),
		testlib.GetManagedKubeCloudConfigMap(testRealVCenter, "Datacenter"),
		testlib.GetSecretForVCenter(testRealVCenter),
	}
	commonAPIClient := testlib.NewFakeClients(objects, testlib.MakeFakeDriverInstance(), infra)
	stopCh := make(chan struct{})
	defer close(stopCh)
	testlib.StartFakeInformer(commonAPIClient, stopCh)
	if err := testlib.AddInitialObjects(objects, commonAPIClient); err != nil {
		t.Fatalf("failed to add objects: %v", err)
	}
	testlib.WaitForSync(commonAPIClient, stopCh)

	gates := featuregates.NewFeatureGate(
		[]configv1.FeatureGateName{features.FeatureGateVSphereMultiVCenterDay2},
		nil,
	)
	ctrl := newVsphereControllerWithGates(commonAPIClient, gates)
	cfg, err := ctrl.loadCloudConfig(infra)
	if err != nil {
		t.Fatalf("loadCloudConfig: %v", err)
	}

	secret, err := ctrl.applyClusterCSIDriverChange(infra, cfg, testlib.GetClusterCSIDriver(false), "ds://url")
	if err != nil {
		t.Fatalf("applyClusterCSIDriverChange: %v", err)
	}
	cloudConf := string(secret.Data["cloud.conf"])
	if !strings.Contains(cloudConf, testRealVCenter) {
		t.Fatalf("expected CSI secret to contain real vCenter %q, got:\n%s", testRealVCenter, cloudConf)
	}
	if strings.Contains(cloudConf, "vcenterplaceholder") {
		t.Fatalf("CSI secret must not contain placeholder vCenter, got:\n%s", cloudConf)
	}
}

func TestGetUserAndPasswordMissingKey(t *testing.T) {
	infra := testlib.GetInfraObject()
	objects := []runtime.Object{testlib.GetSecret()}
	commonAPIClient := testlib.NewFakeClients(objects, testlib.MakeFakeDriverInstance(), infra)
	stopCh := make(chan struct{})
	defer close(stopCh)
	testlib.StartFakeInformer(commonAPIClient, stopCh)
	if err := testlib.AddInitialObjects(objects, commonAPIClient); err != nil {
		t.Fatalf("failed to add objects: %v", err)
	}
	testlib.WaitForSync(commonAPIClient, stopCh)

	_, _, err := getUserAndPassword(testRealVCenter, commonAPIClient.SecretInformer)
	if err == nil {
		t.Fatalf("expected missing credential key error")
	}
	if !strings.Contains(err.Error(), testRealVCenter+".username") {
		t.Fatalf("expected username key in error, got: %v", err)
	}
}

func TestLoadCloudConfigRejectsExtraManagedVCenters(t *testing.T) {
	infra := testlib.GetInfraWithVCenter(testRealVCenter)
	managed := testlib.GetManagedKubeCloudConfigMap(testRealVCenter, "Datacenter")
	managed.Data[managedCloudConfigKey] = `
global:
  insecureFlag: false
  secretName: vsphere-creds
  secretNamespace: kube-system
vcenter:
  vcenter.ci.example.com:
    server: vcenter.ci.example.com
    port: 443
    insecureFlag: false
    datacenters:
    - Datacenter
  stale.example.com:
    server: stale.example.com
    port: 443
    insecureFlag: false
    datacenters:
    - Datacenter
`
	objects := []runtime.Object{
		testlib.GetPlaceholderCloudConfigMap(),
		managed,
		testlib.GetSecretForVCenter(testRealVCenter),
	}
	commonAPIClient := testlib.NewFakeClients(objects, testlib.MakeFakeDriverInstance(), infra)
	stopCh := make(chan struct{})
	defer close(stopCh)
	testlib.StartFakeInformer(commonAPIClient, stopCh)
	if err := testlib.AddInitialObjects(objects, commonAPIClient); err != nil {
		t.Fatalf("failed to add objects: %v", err)
	}
	testlib.WaitForSync(commonAPIClient, stopCh)

	gates := featuregates.NewFeatureGate(
		[]configv1.FeatureGateName{features.FeatureGateVSphereMultiVCenterDay2},
		nil,
	)
	ctrl := newVsphereControllerWithGates(commonAPIClient, gates)
	_, err := ctrl.loadCloudConfig(infra)
	if err == nil {
		t.Fatalf("expected error for extra managed vCenter keys")
	}
	if !strings.Contains(err.Error(), "unexpected vcenter") {
		t.Fatalf("expected unexpected vcenter error, got: %v", err)
	}
}

func TestExactHostTLSDoesNotForceGlobalInsecure(t *testing.T) {
	managed := &vclib.VSphereConfig{}
	if err := managed.LoadConfig(`
global:
  insecureFlag: false
  secretName: vsphere-creds
  secretNamespace: kube-system
vcenter:
  vcenter.ci.example.com:
    server: vcenter.ci.example.com
    port: 443
    insecureFlag: false
    datacenters:
    - Datacenter
`); err != nil {
		t.Fatalf("LoadConfig managed: %v", err)
	}
	raw := &vclib.VSphereConfig{}
	if err := raw.LoadConfig(`
[Global]
secret-name = "vsphere-creds"
secret-namespace = "kube-system"
insecure-flag = "1"

[VirtualCenter "vcenter.ci.example.com"]
datacenters = "Datacenter"
`); err != nil {
		t.Fatalf("LoadConfig raw: %v", err)
	}
	if raw.Config.Global.InsecureFlag != true {
		t.Fatalf("precondition: raw Global insecure should be true")
	}

	mergeTLSFromRaw(managed, raw)
	insecure, err := managed.IsInsecure(testRealVCenter)
	if err != nil {
		t.Fatalf("IsInsecure: %v", err)
	}
	if insecure {
		t.Fatalf("exact-host match must keep managed insecureFlag:false despite raw Global insecure")
	}
}

func TestConvertToPlatformSpecEmptyInfraUsesManagedVirtualCenter(t *testing.T) {
	infra := testlib.GetInfraObject()
	cfg := &vclib.VSphereConfig{}
	if err := cfg.LoadConfig(`
global:
  insecureFlag: true
  secretName: vsphere-creds
  secretNamespace: kube-system
vcenter:
  vcenter.ci.example.com:
    server: vcenter.ci.example.com
    port: 443
    insecureFlag: true
    datacenters:
    - Datacenter
`); err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	rawLegacy := &vclib.VSphereConfig{}
	if err := rawLegacy.LoadConfig(`
[Global]
secret-name = "vsphere-creds"
secret-namespace = "kube-system"
insecure-flag = "1"

[Workspace]
server = "vcenterplaceholder"
datacenter = "Datacenter"
default-datastore = "LocalDS_0"
folder = "/Datacenter/vm"

[VirtualCenter "vcenterplaceholder"]
datacenters = "Datacenter"
`); err != nil {
		t.Fatalf("LoadConfig raw: %v", err)
	}
	cfg.LegacyConfig = selectiveLegacyWorkspace(rawLegacy.LegacyConfig, testRealVCenter)

	ConvertToPlatformSpec(cfg, infra)
	if infra.Spec.PlatformSpec.VSphere == nil || len(infra.Spec.PlatformSpec.VSphere.VCenters) != 1 {
		t.Fatalf("expected one Infra vCenter from managed Config, got %+v", infra.Spec.PlatformSpec.VSphere)
	}
	if got := infra.Spec.PlatformSpec.VSphere.VCenters[0].Server; got != testRealVCenter {
		t.Fatalf("expected server %q, got %q", testRealVCenter, got)
	}
}

func TestExactHostTLSMatchesByServerIdentity(t *testing.T) {
	managed := &vclib.VSphereConfig{}
	if err := managed.LoadConfig(`
global:
  insecureFlag: false
  secretName: vsphere-creds
  secretNamespace: kube-system
vcenter:
  tenant-a:
    server: vcenter.ci.example.com
    insecureFlag: false
    datacenters:
    - Datacenter
`); err != nil {
		t.Fatalf("LoadConfig managed: %v", err)
	}
	raw := &vclib.VSphereConfig{}
	if err := raw.LoadConfig(`
[Global]
secret-name = "vsphere-creds"
secret-namespace = "kube-system"
insecure-flag = "0"
ca-file = "/etc/ssl/raw-ca.pem"

[VirtualCenter "vcenter.ci.example.com"]
insecure-flag = "0"
ca-file = "/etc/ssl/vc-ca.pem"
datacenters = "Datacenter"
`); err != nil {
		t.Fatalf("LoadConfig raw: %v", err)
	}

	mergeTLSFromRaw(managed, raw)
	managedVC := managed.Config.VirtualCenter["tenant-a"]
	if managedVC == nil {
		t.Fatalf("expected tenant-a managed entry")
	}
	if managedVC.CAFile != "/etc/ssl/vc-ca.pem" {
		t.Fatalf("expected CA merged by server identity, got %q", managedVC.CAFile)
	}
	if managedVC.InsecureFlag {
		t.Fatalf("exact-host merge must keep managed insecureFlag:false")
	}
}

// Raw may contain a map key that names host A while its server field points at B.
// Exact-host TLS must follow server identity, not the misleading key.
func TestExactHostTLSIgnoresMismatchedKeyIdentity(t *testing.T) {
	managed := &vclib.VSphereConfig{}
	if err := managed.LoadConfig(`
global:
  insecureFlag: false
  secretName: vsphere-creds
  secretNamespace: kube-system
vcenter:
  tenant-a:
    server: a.example.com
    insecureFlag: false
    datacenters:
    - Datacenter
`); err != nil {
		t.Fatalf("LoadConfig managed: %v", err)
	}
	raw := &vclib.VSphereConfig{}
	if err := raw.LoadConfig(`
global:
  insecureFlag: false
  secretName: vsphere-creds
  secretNamespace: kube-system
vcenter:
  a.example.com:
    server: b.example.com
    caFile: /etc/ssl/wrong-ca.pem
    datacenters:
    - Datacenter
  tenant-a:
    server: a.example.com
    caFile: /etc/ssl/correct-ca.pem
    datacenters:
    - Datacenter
`); err != nil {
		t.Fatalf("LoadConfig raw: %v", err)
	}

	mergeTLSFromRaw(managed, raw)
	managedVC := managed.Config.VirtualCenter["tenant-a"]
	if managedVC == nil {
		t.Fatalf("expected tenant-a managed entry")
	}
	if managedVC.CAFile != "/etc/ssl/correct-ca.pem" {
		t.Fatalf("expected CA from identity-matched tenant entry, got %q", managedVC.CAFile)
	}
}

func TestValidateConfigRejectsDuplicateServerEntries(t *testing.T) {
	infra := testlib.GetInfraWithVCenter(testRealVCenter)
	cfg := &vclib.VSphereConfig{}
	if err := cfg.LoadConfig(`
global:
  secretName: vsphere-creds
  secretNamespace: kube-system
vcenter:
  tenant-a:
    server: vcenter.ci.example.com
    datacenters:
    - Datacenter
  vcenter.ci.example.com:
    server: vcenter.ci.example.com
    datacenters:
    - Datacenter
`); err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	err := validateConfigForInfra(cfg, infra)
	if err == nil {
		t.Fatalf("expected error for additional managed entry for already matched server")
	}
	if !strings.Contains(err.Error(), "additional vcenter entry") {
		t.Fatalf("expected additional vcenter entry error, got: %v", err)
	}
}

func TestValidateConfigAllowsSingleTenantReference(t *testing.T) {
	infra := testlib.GetInfraWithVCenter(testRealVCenter)
	cfg := &vclib.VSphereConfig{}
	if err := cfg.LoadConfig(`
global:
  secretName: vsphere-creds
  secretNamespace: kube-system
vcenter:
  tenant-a:
    server: vcenter.ci.example.com
    datacenters:
    - Datacenter
`); err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if err := validateConfigForInfra(cfg, infra); err != nil {
		t.Fatalf("single tenant-reference entry should be valid: %v", err)
	}
}

func TestValidateConfigRejectsInfraKeyServerCollision(t *testing.T) {
	infra := testlib.GetInfraObject()
	infra.Spec.PlatformSpec.VSphere = &configv1.VSpherePlatformSpec{
		VCenters: []configv1.VSpherePlatformVCenterSpec{
			{Server: "a.example.com", Datacenters: []string{"Datacenter"}},
			{Server: "b.example.com", Datacenters: []string{"Datacenter"}},
		},
	}
	cfg := &vclib.VSphereConfig{}
	if err := cfg.LoadConfig(`
global:
  secretName: vsphere-creds
  secretNamespace: kube-system
vcenter:
  a.example.com:
    server: b.example.com
    datacenters:
    - Datacenter
  tenant-a:
    server: a.example.com
    datacenters:
    - Datacenter
`); err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	err := validateConfigForInfra(cfg, infra)
	if err == nil {
		t.Fatalf("expected error for Infra map-key/server collision")
	}
	if !strings.Contains(err.Error(), "mismatched server") {
		t.Fatalf("expected mismatched server error, got: %v", err)
	}
}

func TestPlaceholderTLSKeepsManagedInsecureFlag(t *testing.T) {
	managed := &vclib.VSphereConfig{}
	if err := managed.LoadConfig(`
global:
  insecureFlag: false
  secretName: vsphere-creds
  secretNamespace: kube-system
vcenter:
  vcenter.ci.example.com:
    server: vcenter.ci.example.com
    insecureFlag: false
    datacenters:
    - Datacenter
`); err != nil {
		t.Fatalf("LoadConfig managed: %v", err)
	}
	raw := &vclib.VSphereConfig{}
	if err := raw.LoadConfig(`
[Global]
secret-name = "vsphere-creds"
secret-namespace = "kube-system"
insecure-flag = "1"
ca-file = "/etc/ssl/placeholder-ca.pem"

[VirtualCenter "vcenterplaceholder"]
datacenters = "Datacenter"
`); err != nil {
		t.Fatalf("LoadConfig raw: %v", err)
	}

	mergeTLSFromRaw(managed, raw)
	managedVC := managed.Config.VirtualCenter[testRealVCenter]
	if managedVC == nil {
		t.Fatalf("expected managed entry")
	}
	if managedVC.InsecureFlag {
		t.Fatalf("placeholder merge must keep managed insecureFlag:false")
	}
	if managedVC.CAFile != "/etc/ssl/placeholder-ca.pem" {
		t.Fatalf("expected placeholder CA overlay, got %q", managedVC.CAFile)
	}
}

func TestFindVirtualCenterPrefersSortedIdentityMatch(t *testing.T) {
	cfg := &vclib.VSphereConfig{}
	if err := cfg.LoadConfig(`
global:
  secretName: vsphere-creds
  secretNamespace: kube-system
vcenter:
  z-tenant:
    server: vcenter.ci.example.com
    caFile: /etc/ssl/z.pem
    datacenters:
    - Datacenter
  a-tenant:
    server: vcenter.ci.example.com
    caFile: /etc/ssl/a.pem
    datacenters:
    - Datacenter
`); err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	vc, key, ok := findVirtualCenter(cfg, testRealVCenter)
	if !ok || vc == nil {
		t.Fatalf("expected identity match")
	}
	if key != "a-tenant" {
		t.Fatalf("expected lexicographically first tenant key, got %q", key)
	}
	if vc.CAFile != "/etc/ssl/a.pem" {
		t.Fatalf("expected CA from a-tenant, got %q", vc.CAFile)
	}
}

func TestVclibFindVirtualCenterIgnoresMismatchedKey(t *testing.T) {
	cfg := &vclib.VSphereConfig{}
	if err := cfg.LoadConfig(`
global:
  secretName: vsphere-creds
  secretNamespace: kube-system
vcenter:
  a.example.com:
    server: b.example.com
    caFile: /etc/ssl/wrong.pem
    datacenters:
    - Datacenter
  tenant-a:
    server: a.example.com
    caFile: /etc/ssl/correct.pem
    datacenters:
    - Datacenter
`); err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	host, err := cfg.GetVCenterHostname("a.example.com")
	if err != nil {
		t.Fatalf("GetVCenterHostname: %v", err)
	}
	if host != "a.example.com" {
		t.Fatalf("expected identity-aware hostname a.example.com, got %q", host)
	}
	ca, _ := cfg.GetTLSTrust("a.example.com")
	if ca != "/etc/ssl/correct.pem" {
		t.Fatalf("expected CA from tenant-a, got %q", ca)
	}
}

func TestPlaceholderTLSOnlyForAssistedPlaceholder(t *testing.T) {
	managed := &vclib.VSphereConfig{}
	if err := managed.LoadConfig(`
global:
  insecureFlag: false
  secretName: vsphere-creds
  secretNamespace: kube-system
vcenter:
  new.example.com:
    server: new.example.com
    insecureFlag: false
    datacenters:
    - Datacenter
`); err != nil {
		t.Fatalf("LoadConfig managed: %v", err)
	}
	raw := &vclib.VSphereConfig{}
	if err := raw.LoadConfig(`
[Global]
secret-name = "vsphere-creds"
secret-namespace = "kube-system"
insecure-flag = "1"

[VirtualCenter "old.example.com"]
insecure-flag = "1"
datacenters = "Datacenter"
`); err != nil {
		t.Fatalf("LoadConfig raw: %v", err)
	}

	mergeTLSFromRaw(managed, raw)
	insecure, err := managed.IsInsecure("new.example.com")
	if err != nil {
		t.Fatalf("IsInsecure: %v", err)
	}
	if insecure {
		t.Fatalf("unrelated real-host rename must not remapped TLS/insecure from raw")
	}
}

func TestLoadCloudConfigRejectsMissingDatacenter(t *testing.T) {
	infra := testlib.GetInfraWithVCenter(testRealVCenter)
	infra.Spec.PlatformSpec.VSphere.VCenters[0].Datacenters = []string{"DC0", "DC1"}
	managed := testlib.GetManagedKubeCloudConfigMap(testRealVCenter, "DC0")
	objects := []runtime.Object{
		testlib.GetPlaceholderCloudConfigMap(),
		managed,
		testlib.GetSecretForVCenter(testRealVCenter),
	}
	commonAPIClient := testlib.NewFakeClients(objects, testlib.MakeFakeDriverInstance(), infra)
	stopCh := make(chan struct{})
	defer close(stopCh)
	testlib.StartFakeInformer(commonAPIClient, stopCh)
	if err := testlib.AddInitialObjects(objects, commonAPIClient); err != nil {
		t.Fatalf("failed to add objects: %v", err)
	}
	testlib.WaitForSync(commonAPIClient, stopCh)

	gates := featuregates.NewFeatureGate(
		[]configv1.FeatureGateName{features.FeatureGateVSphereMultiVCenterDay2},
		nil,
	)
	ctrl := newVsphereControllerWithGates(commonAPIClient, gates)
	_, err := ctrl.loadCloudConfig(infra)
	if err == nil {
		t.Fatalf("expected error for missing Infrastructure datacenter in managed config")
	}
	if !strings.Contains(err.Error(), "missing datacenter") {
		t.Fatalf("expected missing datacenter error, got: %v", err)
	}
}

func TestNewVSphereConnectionCarriesTLSTrust(t *testing.T) {
	cfg := &vclib.VSphereConfig{}
	if err := cfg.LoadConfig(`
global:
  insecureFlag: false
  secretName: vsphere-creds
  secretNamespace: kube-system
vcenter:
  vcenter.ci.example.com:
    server: vcenter.ci.example.com
    insecureFlag: false
    caFile: /etc/ssl/vc-ca.pem
    thumbprint: ab:cd
    datacenters:
    - Datacenter
`); err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	conn, err := vclib.NewVSphereConnection("user", "pass", testRealVCenter, cfg)
	if err != nil {
		t.Fatalf("NewVSphereConnection: %v", err)
	}
	if conn.CAFile != "/etc/ssl/vc-ca.pem" {
		t.Fatalf("expected CAFile to be retained, got %q", conn.CAFile)
	}
	if conn.Thumbprint != "ab:cd" {
		t.Fatalf("expected Thumbprint to be retained, got %q", conn.Thumbprint)
	}
	if conn.Insecure {
		t.Fatalf("expected Insecure false")
	}
}

func TestMultiVCenterSkipsWorkspaceMerge(t *testing.T) {
	infra := testlib.GetZonalMultiVCenterInfra()
	managed := &vclib.VSphereConfig{}
	if err := managed.LoadConfig(`
global:
  secretName: vsphere-creds
  secretNamespace: kube-system
vcenter:
  vcenter.lan:
    server: vcenter.lan
    datacenters:
    - DC0
  vcenter2.lan:
    server: vcenter2.lan
    datacenters:
    - DC1
`); err != nil {
		t.Fatalf("LoadConfig managed: %v", err)
	}
	raw := &vclib.VSphereConfig{}
	if err := raw.LoadConfig(`
[Global]
secret-name = "vsphere-creds"
secret-namespace = "kube-system"
insecure-flag = "1"

[Workspace]
server = "vcenterplaceholder"
datacenter = "Datacenter"
default-datastore = "LocalDS_0"
folder = "/Datacenter/vm"

[VirtualCenter "vcenterplaceholder"]
datacenters = "Datacenter"
`); err != nil {
		t.Fatalf("LoadConfig raw: %v", err)
	}

	mergeWorkspaceAndTLSFromRaw(managed, raw, infra)
	if managed.LegacyConfig != nil {
		t.Fatalf("multi-vCenter Infra must not attach single-valued Workspace LegacyConfig")
	}
}
