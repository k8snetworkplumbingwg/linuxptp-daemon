package controller

import (
	"context"
	"errors"
	"testing"

	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/daemon"
	ptpv2alpha1 "github.com/k8snetworkplumbingwg/ptp-operator/api/v2alpha1"
	"github.com/stretchr/testify/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// MockHardwareConfigHandler implements HardwareConfigUpdateHandler for testing
type MockHardwareConfigHandler struct {
	LastUpdateConfigs      []ptpv2alpha1.HardwareConfig
	CurrentHardwareConfigs []ptpv2alpha1.HardwareConfig // Configs that are "currently applied" in the system
	UpdateCallCount        int
	UpdateError            error // Set this to simulate update failures
}

func (m *MockHardwareConfigHandler) UpdateHardwareConfig(hwConfigs []ptpv2alpha1.HardwareConfig) error {
	m.LastUpdateConfigs = hwConfigs
	m.UpdateCallCount++
	// Update current configs to simulate what's applied in the system
	m.CurrentHardwareConfigs = make([]ptpv2alpha1.HardwareConfig, len(hwConfigs))
	for i := range hwConfigs {
		m.CurrentHardwareConfigs[i] = *hwConfigs[i].DeepCopy()
	}
	return m.UpdateError
}

func (m *MockHardwareConfigHandler) GetCurrentHardwareConfigs() []ptpv2alpha1.HardwareConfig {
	if m == nil {
		return []ptpv2alpha1.HardwareConfig{}
	}
	// Return a copy of current configs
	result := make([]ptpv2alpha1.HardwareConfig, len(m.CurrentHardwareConfigs))
	for i := range m.CurrentHardwareConfigs {
		result[i] = *m.CurrentHardwareConfigs[i].DeepCopy()
	}
	return result
}

// Helper function to create a test hardware config
func createTestHardwareConfig(name, profileName, relatedPtpProfile string) ptpv2alpha1.HardwareConfig {
	return ptpv2alpha1.HardwareConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "openshift-ptp",
		},
		Spec: ptpv2alpha1.HardwareConfigSpec{
			Profile: ptpv2alpha1.HardwareProfile{
				Name:        stringPtr(profileName),
				Description: stringPtr("Test profile"),
				ClockChain: &ptpv2alpha1.ClockChain{
					Structure: []ptpv2alpha1.Subsystem{
						{
							Name: "test-subsystem",
							DPLL: ptpv2alpha1.DPLL{
								NetworkInterface: "ens1f0",
							},
							Ethernet: []ptpv2alpha1.Ethernet{
								{
									Ports: []string{"ens1f0"},
								},
							},
						},
					},
				},
			},
			RelatedPtpProfileName: relatedPtpProfile,
		},
	}
}

type statusSyncClient struct {
	client.Client
	config *ptpv2alpha1.HardwareConfig
	writer *statusSyncWriter
}

func (c *statusSyncClient) Get(_ context.Context, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	*obj.(*ptpv2alpha1.HardwareConfig) = *c.config.DeepCopy()
	return nil
}

func (c *statusSyncClient) Status() client.SubResourceWriter {
	return c.writer
}

type statusSyncWriter struct {
	client.SubResourceWriter
	config *ptpv2alpha1.HardwareConfig
}

func (w *statusSyncWriter) Update(_ context.Context, obj client.Object, _ ...client.SubResourceUpdateOption) error {
	w.config.Status = obj.(*ptpv2alpha1.HardwareConfig).Status
	return nil
}

func TestSyncHardwareConfigStatuses(t *testing.T) {
	config := createTestHardwareConfig("test-config", "test-profile", "profile-a")
	config.Status.MatchedNodes = []ptpv2alpha1.MatchedNode{{NodeName: "node-a", PtpProfile: "profile-a"}}
	config.Status.Sources = []ptpv2alpha1.SourceStatus{{Name: "PTP"}}

	applied := *config.DeepCopy()
	applied.Status.Sources = []ptpv2alpha1.SourceStatus{
		{Name: "PTP"},
		{Name: "GNSS", Gnss: &ptpv2alpha1.GNSSStatus{TTYDevice: "/dev/ttyS2"}},
	}

	kubeClient := &statusSyncClient{config: &config, writer: &statusSyncWriter{config: &config}}
	reconciler := &HardwareConfigReconciler{
		Client: kubeClient,
		HardwareConfigHandler: &MockHardwareConfigHandler{
			CurrentHardwareConfigs: []ptpv2alpha1.HardwareConfig{applied},
		},
	}

	err := reconciler.syncHardwareConfigStatuses(context.Background(), []ptpv2alpha1.HardwareConfig{config})
	assert.NoError(t, err)

	updated := &ptpv2alpha1.HardwareConfig{}
	assert.NoError(t, kubeClient.Get(context.Background(), client.ObjectKeyFromObject(&config), updated))
	assert.Equal(t, applied.Status.Sources, updated.Status.Sources)
	assert.Equal(t, config.Status.MatchedNodes, updated.Status.MatchedNodes, "unrelated status fields should be preserved")
}

func TestSyncHardwareConfigStatusesWhenApplicableStatusAliasesDaemonStatus(t *testing.T) {
	apiConfig := createTestHardwareConfig("test-config", "test-profile", "profile-a")
	apiConfig.Status.Sources = []ptpv2alpha1.SourceStatus{{
		Name: "GNSS",
		Gnss: &ptpv2alpha1.GNSSStatus{TTYDevice: "/dev/ttyS2"},
	}}
	storedConfig := *apiConfig.DeepCopy()

	// Model UpdateHardwareConfig retaining a shallow copy of applicableConfig:
	// the manager's status replacement also changes applicableConfig, but must
	// not make the sync mistake that the API has already been updated.
	applicableConfig := *apiConfig.DeepCopy()
	managerConfig := applicableConfig
	managerConfig.Status.Sources[0].Gnss = &ptpv2alpha1.GNSSStatus{
		TTYDevice:   "/dev/ttyS2",
		MatchResult: "Matched GNSS tty exposed by USB device 1546:01a9",
	}

	kubeClient := &statusSyncClient{config: &storedConfig, writer: &statusSyncWriter{config: &storedConfig}}
	reconciler := &HardwareConfigReconciler{
		Client: kubeClient,
		HardwareConfigHandler: &MockHardwareConfigHandler{
			CurrentHardwareConfigs: []ptpv2alpha1.HardwareConfig{managerConfig},
		},
	}

	assert.NoError(t, reconciler.syncHardwareConfigStatuses(context.Background(), []ptpv2alpha1.HardwareConfig{applicableConfig}))
	assert.Equal(t, "Matched GNSS tty exposed by USB device 1546:01a9", storedConfig.Status.Sources[0].Gnss.MatchResult)
}

type hardwareConfigListClient struct {
	client.Client
	configs []ptpv2alpha1.HardwareConfig
}

func (c *hardwareConfigListClient) List(_ context.Context, list client.ObjectList, _ ...client.ListOption) error {
	list.(*ptpv2alpha1.HardwareConfigList).Items = c.configs
	return nil
}

func TestHardwareConfigPublicationRetries(t *testing.T) {
	configs := []ptpv2alpha1.HardwareConfig{
		createTestHardwareConfig("config1", "profile1", "active-profile"),
		createTestHardwareConfig("config2", "profile2", "other-profile"),
	}
	handler := &MockHardwareConfigHandler{UpdateError: errors.New("update failed")}
	r := &HardwareConfigReconciler{Client: &hardwareConfigListClient{configs: configs},
		HardwareConfigHandler: handler, ConfigUpdate: &daemon.LinuxPTPConfUpdate{}}
	result, err := r.reconcileAllConfigs(context.Background())
	assert.NoError(t, err)
	assert.Equal(t, backoffTime, result.RequeueAfter)
	handler.UpdateError = nil
	result, err = r.reconcileAllConfigs(context.Background())
	assert.NoError(t, err)
	assert.Zero(t, result.RequeueAfter)
	assert.Equal(t, configs, handler.LastUpdateConfigs)
	assert.Equal(t, 2, handler.UpdateCallCount)
}

// TestMockHandlerReturnsError tests that the mock handler returns configured errors
func TestMockHandlerReturnsError(t *testing.T) {
	mockHandler := &MockHardwareConfigHandler{
		UpdateError: errors.New("update failed"),
	}

	newConfigs := []ptpv2alpha1.HardwareConfig{
		createTestHardwareConfig("config1", "profile1-modified", "active-profile"),
	}

	// Verify mock returns error as configured
	err := mockHandler.UpdateHardwareConfig(newConfigs)
	assert.Error(t, err, "Mock should return configured error")
	assert.Equal(t, 1, mockHandler.UpdateCallCount, "Update should have been called once")
}

func TestHardwareConfigReconcilerFields(t *testing.T) {
	mockHandler := &MockHardwareConfigHandler{}
	configUpdate := &daemon.LinuxPTPConfUpdate{}

	reconciler := &HardwareConfigReconciler{
		NodeName:              "test-node",
		HardwareConfigHandler: mockHandler,
		ConfigUpdate:          configUpdate,
	}

	assert.Equal(t, "test-node", reconciler.NodeName)
	assert.NotNil(t, reconciler.HardwareConfigHandler)
	assert.NotNil(t, reconciler.ConfigUpdate)
}
