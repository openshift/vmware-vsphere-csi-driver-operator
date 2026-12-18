package vclib

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/openshift/vmware-vsphere-csi-driver-operator/pkg/version"
	"github.com/vmware/govmomi/cns"
	"github.com/vmware/govmomi/vapi/rest"
	"github.com/vmware/govmomi/vim25"
	"github.com/vmware/govmomi/vim25/soap"
	"k8s.io/cloud-provider-vsphere/pkg/common/config"
	legacy "k8s.io/legacy-cloud-providers/vsphere"

	"github.com/vmware/govmomi"
	"github.com/vmware/govmomi/session"
	"gopkg.in/gcfg.v1"
	"k8s.io/klog/v2"
)

const apiTimeout = 10 * time.Minute

var (
	clientLock sync.Mutex
)

// VSphereConnection contains information for connecting to vCenter
type VSphereConnection struct {
	Client     *govmomi.Client
	RestClient *rest.Client
	cnsClient  *cns.Client
	Username   string
	Password   string
	Hostname   string
	Port       string
	Insecure   bool
	CAFile     string
	Thumbprint string
	Config     *VSphereConfig
}

// VSphereConfig contains configuration for cloud provider.  It wraps the legacy version and the newer upstream version
// with yaml support
type VSphereConfig struct {
	Config       *config.Config
	LegacyConfig *legacy.VSphereConfig
}

// LoadConfig load the desired config into this config object.
func (c *VSphereConfig) LoadConfig(data string) error {
	var err error
	c.Config, err = config.ReadConfig([]byte(data))
	if err != nil {
		return err
	}

	// Load legacy if cfgString is not yaml.  May be needed in areas that require legacy logic.
	lCfg := &legacy.VSphereConfig{}
	err = gcfg.ReadStringInto(lCfg, data)
	if err != nil {
		// For now, we can just log an info so that we know.
		klog.V(4).Info("Unable to load cloud config as legacy ini.")
		return nil
	}

	c.LegacyConfig = lCfg
	return nil
}

// GetVCenterHostname get the vcenter's hostname.
func (c *VSphereConfig) GetVCenterHostname(vcenter string) (string, error) {
	vcenterConfig, ok := c.findVirtualCenter(vcenter)
	if ok {
		if vcenterConfig.VCenterIP != "" {
			return vcenterConfig.VCenterIP, nil
		}
		return vcenter, nil
	}
	return "", errors.New("vcenter not found")
}

// IsInsecure returns true if the vcenter is configured to have an insecure connection.
func (c *VSphereConfig) IsInsecure(vcenter string) (bool, error) {
	vcenterConfig, ok := c.findVirtualCenter(vcenter)
	if ok {
		return vcenterConfig.InsecureFlag, nil
	}
	return true, errors.New("vcenter not found")
}

func (c *VSphereConfig) findVirtualCenter(vcenter string) (*config.VirtualCenterConfig, bool) {
	if c == nil || c.Config == nil || vcenter == "" {
		return nil, false
	}
	// Accept a map-key hit only when that entry's server identity matches.
	// A key that names host A but whose server field points at B must not
	// satisfy a lookup for A (credentials for A would otherwise target B).
	if vc, ok := c.Config.VirtualCenter[vcenter]; ok && vc != nil {
		if vc.VCenterIP == "" || vc.VCenterIP == vcenter {
			return vc, true
		}
	}
	for _, vc := range c.Config.VirtualCenter {
		if vc != nil && vc.VCenterIP == vcenter {
			return vc, true
		}
	}
	return nil, false
}

// GetDatacenters gets the datacenters.  Falls back to legacy style ini lookup if vcenter not found in primary config.
func (c *VSphereConfig) GetDatacenters(vcenter string) ([]string, error) {
	var datacenters []string
	if c.Config.VirtualCenter[vcenter] != nil {
		datacenters = strings.Split(c.Config.VirtualCenter[vcenter].Datacenters, ",")
	} else {
		// If here, then legacy config may be in use.
		if c.LegacyConfig == nil {
			return nil, errors.New("legacy config not found")
		}
		datacenters = []string{c.LegacyConfig.Workspace.Datacenter}
	}
	klog.V(2).Infof("Gathered the following data centers: %v", datacenters)
	return datacenters, nil
}

// GetWorkspaceDatacenter get the legacy datacenter from workspace config.
func (c *VSphereConfig) GetWorkspaceDatacenter() (string, error) {
	if c.LegacyConfig == nil {
		return "", errors.New("legacy config not found")
	}
	return c.LegacyConfig.Workspace.Datacenter, nil
}

// GetDefaultDatastore get the default datastore.  This is primarily used with legacy ini config.
func (c *VSphereConfig) GetDefaultDatastore() (string, error) {
	if c.LegacyConfig == nil {
		return "", errors.New("legacy config not found")
	}
	return c.LegacyConfig.Workspace.DefaultDatastore, nil
}

func NewVSphereConnection(username, password, vcenter string, cfg *VSphereConfig) (*VSphereConnection, error) {
	hostname, err := cfg.GetVCenterHostname(vcenter)
	if err != nil {
		return nil, err
	}
	isInsecure, err := cfg.IsInsecure(vcenter)
	if err != nil {
		return nil, err
	}
	caFile, thumbprint := cfg.GetTLSTrust(vcenter)
	return &VSphereConnection{
		Username:   username,
		Password:   password,
		Config:     cfg,
		Hostname:   hostname,
		Insecure:   isInsecure,
		CAFile:     caFile,
		Thumbprint: thumbprint,
	}, nil
}

// GetTLSTrust returns CA file and certificate thumbprint for the vCenter entry.
func (c *VSphereConfig) GetTLSTrust(vcenter string) (caFile, thumbprint string) {
	if c == nil || c.Config == nil {
		return "", ""
	}
	vc, ok := c.findVirtualCenter(vcenter)
	if !ok {
		return c.Config.Global.CAFile, c.Config.Global.Thumbprint
	}
	caFile = vc.CAFile
	if caFile == "" {
		caFile = c.Config.Global.CAFile
	}
	thumbprint = vc.Thumbprint
	if thumbprint == "" {
		thumbprint = c.Config.Global.Thumbprint
	}
	return caFile, thumbprint
}

// Connect makes connection to vCenter and sets VSphereConnection.Client.
// If connection.Client is already set, it obtains the existing user session.
// if user session is not valid, connection.Client will be set to the new client.
func (connection *VSphereConnection) Connect(ctx context.Context) error {
	clientLock.Lock()
	defer clientLock.Unlock()
	var err error

	if connection.Client == nil {
		klog.V(4).Infof("vcenter-csi creating new vcenter connection")
		err = connection.NewClient(ctx)
		if err != nil {
			klog.Errorf("Failed to create govmomi client. err: %+v", err)
			return err
		}
		return nil
	}
	return nil
}

func (connection *VSphereConnection) GetVersionInfo() (string, string, error) {
	if connection.Client == nil {
		return "", "", fmt.Errorf("no connection found to vcenter")
	}
	return connection.Client.Client.ServiceContent.About.ApiVersion, connection.Client.Client.ServiceContent.About.Build, nil
}

func (connection *VSphereConnection) NewClient(ctx context.Context) error {
	serverAddress := connection.Hostname
	serverURL, err := soap.ParseURL(serverAddress)
	if err != nil {
		return fmt.Errorf("failed to parse config file: %s", err)
	}
	tctx, cancel := context.WithTimeout(ctx, apiTimeout)
	defer cancel()

	klog.V(4).Infof("Connecting to %s as %s, insecure %t", serverAddress, connection.Username, connection.Insecure)

	// Set user to nil to prevent login during client creation.
	// See https://github.com/vmware/govmomi/blob/main/client.go#L91
	serverURL.User = nil

	// Build the SOAP client explicitly so CA/thumbprint trust can be applied while
	// keeping certificate verification enabled when Insecure is false.
	soapClient := soap.NewClient(serverURL, connection.Insecure)
	// When Insecure is true the client skips verification; loading a CA is
	// unnecessary and can fail reconciliation if the CA file is missing.
	if !connection.Insecure && connection.CAFile != "" {
		if err := soapClient.SetRootCAs(connection.CAFile); err != nil {
			return fmt.Errorf("failed to configure vCenter CA file %q: %w", connection.CAFile, err)
		}
	}
	if !connection.Insecure && connection.Thumbprint != "" {
		soapClient.SetThumbprint(serverURL.Host, connection.Thumbprint)
	}

	vimClient, err := vim25.NewClient(tctx, soapClient)
	if err != nil {
		return err
	}
	operatorVersion := version.Get()
	vimClient.UserAgent = fmt.Sprintf("vmware-vsphere-csi-driver-operator/%s", operatorVersion)

	client := &govmomi.Client{
		Client:         vimClient,
		SessionManager: session.NewManager(vimClient),
	}

	userInfo := url.UserPassword(connection.Username, connection.Password)
	err = client.Login(ctx, userInfo)
	if err != nil {
		msg := fmt.Sprintf("error logging into vcenter: %v", err)
		klog.Errorf("%s", msg)
		return fmt.Errorf("%s", msg)
	}
	connection.Client = client
	restClient := rest.NewClient(client.Client)
	err = restClient.Login(ctx, userInfo)
	if err != nil {
		msg := fmt.Sprintf("error logging into vcenter RESTful services: %v", err)
		klog.Errorf("%s", msg)
		return fmt.Errorf("%s", msg)
	}
	connection.RestClient = restClient
	return nil
}

// Logout calls SessionManager.Logout for the given connection.
func (connection *VSphereConnection) Logout(ctx context.Context) error {
	clientLock.Lock()
	c := connection.Client
	clientLock.Unlock()

	klog.V(4).Infof("vcenter-csi logging out from vcenter")
	if c == nil {
		return fmt.Errorf("no connection found to vcenter")
	}
	if connection.RestClient != nil {
		restLogoutError := connection.RestClient.Logout(ctx)
		if restLogoutError != nil {
			klog.Errorf("error logging out from rest session: %v", restLogoutError)
		}
	}
	return connection.Client.Logout(ctx)
}

func (connection *VSphereConnection) LoginToCNS(ctx context.Context) error {
	// Create CNS client
	cnsClient, err := cns.NewClient(ctx, connection.VimClient())
	if err != nil {
		msg := fmt.Errorf("error creating cns client: %v", err)
		klog.Error(msg)
		return msg
	}
	connection.cnsClient = cnsClient
	return nil
}

func (connection *VSphereConnection) VimClient() *vim25.Client {
	return connection.Client.Client
}

// Return default datacenter configured in Config
// TODO: Do we need to setup and handle multiple datacenters?
func (connection *VSphereConnection) DefaultDatacenter() (string, error) {
	return connection.Config.GetWorkspaceDatacenter()
}

func (connection *VSphereConnection) CnsClient() *cns.Client {
	return connection.cnsClient
}
