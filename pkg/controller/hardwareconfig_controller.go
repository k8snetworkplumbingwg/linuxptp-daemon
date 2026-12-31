// Package controller provides Kubernetes controller functionality for PTP configuration.
package controller

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/golang/glog"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/daemon"
	ptpv2alpha1 "github.com/k8snetworkplumbingwg/ptp-operator/api/v2alpha1"
)

const (
	backoffTime = 15 * time.Second
)

// HardwareConfigUpdateHandler publishes hardware candidates and exposes applied status.
type HardwareConfigUpdateHandler interface {
	UpdateHardwareConfig(hwConfigs []ptpv2alpha1.HardwareConfig) error
	GetCurrentHardwareConfigs() []ptpv2alpha1.HardwareConfig
}

type gnssStatusChangedHandler interface {
	SetGNSSStatusChangedHandler(func())
}

// HardwareConfigReconciler watches HardwareConfig CRs and forwards them to the daemon.
type HardwareConfigReconciler struct {
	client.Client
	Scheme *runtime.Scheme

	// NodeName is the name of the node this daemon is running on
	NodeName string

	HardwareConfigHandler HardwareConfigUpdateHandler

	ConfigUpdate *daemon.LinuxPTPConfUpdate

	// Recorder is used to record events for HardwareConfig resources
	Recorder record.EventRecorder

	// Serialize publication and status updates.
	reconcileMutex sync.Mutex

	// File watching for hybrid mode (file-based PtpConfig)
	profileDir      string            // Directory containing PtpConfig files (e.g., /etc/linuxptp)
	fileWatcher     *fsnotify.Watcher // Watcher for profile file changes
	fileWatchStopCh chan struct{}     // Channel to stop file watching goroutine
	fileWatchMutex  sync.Mutex        // Protects file watcher operations

	statusSyncMutex sync.Mutex
	statusSyncTimer *time.Timer
}

// Reconcile handles HardwareConfig changes and source status updates.
func (r *HardwareConfigReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	// Log the trigger for debugging
	if req.Namespace == "" && req.Name == "" {
		glog.V(2).Infof("Source status triggered reconciliation for node %s", r.NodeName)
	} else {
		glog.V(2).Infof("Reconciling HardwareConfig name=%s namespace=%s", req.Name, req.Namespace)
	}

	return r.reconcileAllConfigs(ctx)
}

// validateHardwareConfigSeparation ensures no conflicts between hardware configs
func (r *HardwareConfigReconciler) validateHardwareConfigSeparation(hwConfigs []ptpv2alpha1.HardwareConfig) error {
	// Track DPLL subsystems and PTP profile references to detect conflicts
	dpllSubsystems := make(map[string]string) // subsystem -> hardwareconfig name
	ptpProfiles := make(map[string]string)    // ptp profile -> hardwareconfig name

	for _, hwConfig := range hwConfigs {
		hwConfigName := hwConfig.Name

		// Check PTP profile conflicts
		relatedProfile := hwConfig.Spec.RelatedPtpProfileName
		if relatedProfile != "" {
			if existingHwConfig, exists := ptpProfiles[relatedProfile]; exists {
				return fmt.Errorf("PTP profile '%s' is referenced by multiple hardware configs: %s and %s",
					relatedProfile, existingHwConfig, hwConfigName)
			}
			ptpProfiles[relatedProfile] = hwConfigName
		}

		// Check DPLL subsystem conflicts
		if hwConfig.Spec.Profile.ClockChain != nil {
			for _, subsystem := range hwConfig.Spec.Profile.ClockChain.Structure {
				// Get network interface for unique identification
				netIface := subsystem.DPLL.NetworkInterface
				if netIface == "" && len(subsystem.Ethernet) > 0 && len(subsystem.Ethernet[0].Ports) > 0 {
					netIface = subsystem.Ethernet[0].Ports[0]
				}
				subsystemKey := fmt.Sprintf("%s:%s", subsystem.Name, netIface)
				if existingHwConfig, exists := dpllSubsystems[subsystemKey]; exists {
					return fmt.Errorf("configuration error: DPLL subsystem '%s' (NetworkInterface: %s) is addressed by multiple hardware configs: %s and %s",
						subsystem.Name, netIface, existingHwConfig, hwConfigName)
				}
				dpllSubsystems[subsystemKey] = hwConfigName
			}
		}
	}

	glog.Infof("Hardware config validation passed: %d unique PTP profiles, %d unique DPLL subsystems",
		len(ptpProfiles), len(dpllSubsystems))
	return nil
}

// reconcileAllConfigs publishes all hardware candidates; the daemon selects those
// matching the profiles in its rendered configuration.
//
//nolint:unparam // result 0 (ctrl.Result) is always empty, but required to match Reconcile signature
func (r *HardwareConfigReconciler) reconcileAllConfigs(ctx context.Context) (ctrl.Result, error) {
	r.reconcileMutex.Lock()
	defer r.reconcileMutex.Unlock()

	// List all HardwareConfigs in the cluster
	hwConfigList := &ptpv2alpha1.HardwareConfigList{}
	if err := r.List(ctx, hwConfigList); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to list HardwareConfigs: %w", err)
	}

	// Validate hardware config separation before proceeding
	if err := r.validateHardwareConfigSeparation(hwConfigList.Items); err != nil {
		glog.Errorf("Hardware config validation failed: %v", err)
		// Don't return error to avoid controller crash, but log the issue
		// TODO: Set a status condition instead
		//  add a status condition to the HardwareConfig CRD to enable that
		// type HardwareConfigStatus struct {
		// 	MatchedNodes []MatchedNode      `json:"matchedNodes,omitempty" yaml:"matchedNodes,omitempty"`
		// 	Conditions   []metav1.Condition `json:"conditions,omitempty"
	}

	if r.HardwareConfigHandler != nil {
		if err := r.HardwareConfigHandler.UpdateHardwareConfig(hwConfigList.Items); err != nil {
			r.recordUpdateFailure(ctx, r.ConfigUpdate.GetRenderedHardwareConfigs(), err)
			glog.Errorf("Failed to update daemon hardware configuration: %v (will retry after backoff)", err)
			return ctrl.Result{RequeueAfter: backoffTime}, nil
		}
	}

	if err := r.syncHardwareConfigStatuses(ctx, r.ConfigUpdate.GetRenderedHardwareConfigs()); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to sync HardwareConfig source status: %w", err)
	}
	return ctrl.Result{}, nil
}

// formatSourceStatusesForLog renders nested GNSS status values rather than pointer addresses.
func formatSourceStatusesForLog(sources []ptpv2alpha1.SourceStatus) string {
	parts := make([]string, 0, len(sources))
	for _, source := range sources {
		if source.Gnss == nil {
			parts = append(parts, fmt.Sprintf("%s{gnss:nil}", source.Name))
			continue
		}
		parts = append(parts, fmt.Sprintf("%s{gnss:%+v}", source.Name, *source.Gnss))
	}
	return "[" + strings.Join(parts, ", ") + "]"
}

// syncHardwareConfigStatuses copies source initialization status from the daemon
// into the HardwareConfig status subresource.
func (r *HardwareConfigReconciler) syncHardwareConfigStatuses(ctx context.Context, applicableConfigs []ptpv2alpha1.HardwareConfig) error {
	if r.HardwareConfigHandler == nil || len(applicableConfigs) == 0 {
		return nil
	}

	currentByName := make(map[string]ptpv2alpha1.HardwareConfig)
	for _, current := range r.HardwareConfigHandler.GetCurrentHardwareConfigs() {
		currentByName[current.Name] = current
	}

	for _, applicable := range applicableConfigs {
		current, ok := currentByName[applicable.Name]
		if !ok {
			continue
		}

		// Do not compare against applicable.Status.Sources here. The daemon
		// manager may have been given a shallow copy of applicable and mutated
		// its nested status slice while recording a GNSS match. Read the latest
		// API object to compare against authoritative persisted status instead.
		latest := &ptpv2alpha1.HardwareConfig{}
		key := client.ObjectKeyFromObject(&applicable)
		if err := r.Get(ctx, key, latest); err != nil {
			return fmt.Errorf("get HardwareConfig %s for status update: %w", key.Name, err)
		}
		if reflect.DeepEqual(latest.Status.Sources, current.Status.Sources) {
			for _, source := range current.Status.Sources {
				if source.Gnss != nil && source.Gnss.TTYDevice != "" && source.Gnss.MatchResult == "" {
					glog.Warningf("HardwareConfig %q GNSS source %q has a TTY but no matchResult in API and daemon status", key.Name, source.Name)
				}
			}
			glog.V(2).Infof("HardwareConfig %q source status already matches daemon manager: %s", key.Name, formatSourceStatusesForLog(current.Status.Sources))
			continue
		}
		glog.Infof("HardwareConfig %q source status differs: API=%s daemon=%s", key.Name, formatSourceStatusesForLog(latest.Status.Sources), formatSourceStatusesForLog(current.Status.Sources))

		latest.Status.Sources = current.Status.Sources
		glog.Infof("Writing daemon source status to HardwareConfig %q: %s", key.Name, formatSourceStatusesForLog(current.Status.Sources))
		if err := r.Status().Update(ctx, latest); err != nil {
			return fmt.Errorf("update HardwareConfig %s source status: %w", key.Name, err)
		}
		glog.Infof("Updated source status for HardwareConfig %s: %+v", key.Name, current.Status.Sources)
	}
	return nil
}

// recordUpdateFailure records an event and updates status for failed hardware config updates
func (r *HardwareConfigReconciler) recordUpdateFailure(ctx context.Context, configs []ptpv2alpha1.HardwareConfig, err error) {
	if r.Recorder == nil {
		glog.Warningf("Event recorder not available, cannot record failure event")
		return
	}

	// Record events for each affected HardwareConfig
	for _, cfg := range configs {
		// Get the latest version of the config to record event
		latestCfg := &ptpv2alpha1.HardwareConfig{}
		if getErr := r.Get(ctx, client.ObjectKey{Name: cfg.Name, Namespace: cfg.Namespace}, latestCfg); getErr != nil {
			glog.Warningf("Failed to get HardwareConfig %s/%s for event recording: %v", cfg.Namespace, cfg.Name, getErr)
			continue
		}

		r.Recorder.Eventf(
			latestCfg,
			corev1.EventTypeWarning,
			"HardwareConfigUpdateFailed",
			"Failed to update daemon hardware configuration on node %s: %v",
			r.NodeName,
			err,
		)
	}

	// TODO: Update HardwareConfig status with error condition
	// This requires adding Conditions field to HardwareConfigStatus CRD
	// For now, we rely on events for error reporting
}

// SetupWithManager sets up the controller with the Manager
// If enablePtpConfigController is false, file watching will be enabled for hybrid mode
func (r *HardwareConfigReconciler) SetupWithManager(mgr ctrl.Manager, enablePtpConfigController bool, profileDir string) error {
	// Initialize event recorder if not set
	if r.Recorder == nil {
		r.Recorder = mgr.GetEventRecorderFor("hardwareconfig-controller") //nolint:staticcheck // migrating to events.EventRecorder requires API changes
	}

	builder := ctrl.NewControllerManagedBy(mgr).
		For(&ptpv2alpha1.HardwareConfig{})

	if !enablePtpConfigController {
		// Enable file watching for hybrid mode (file-based PtpConfig)
		r.profileDir = profileDir
		if err := r.startFileWatcher(); err != nil {
			glog.Errorf("Failed to start file watcher for PtpConfig files: %v", err)
			// Continue without file watching - the ticker still loads profiles.
		}
	}

	if notifier, ok := r.HardwareConfigHandler.(gnssStatusChangedHandler); ok {
		notifier.SetGNSSStatusChangedHandler(r.scheduleStatusSync)
	}

	return builder.
		WithOptions(controller.Options{
			// Use a custom reconciler name for logging
			RecoverPanic: func() *bool { v := true; return &v }(),
		}).
		Complete(r)
}

// startFileWatcher starts watching the profile file for changes.
func (r *HardwareConfigReconciler) startFileWatcher() error {
	r.fileWatchMutex.Lock()
	defer r.fileWatchMutex.Unlock()

	if r.profileDir == "" {
		return fmt.Errorf("profileDir is not set, cannot start file watcher")
	}

	// Create fsnotify watcher
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		return fmt.Errorf("failed to create fsnotify watcher: %w", err)
	}

	// Watch the profile directory
	if err = watcher.Add(r.profileDir); err != nil {
		watcher.Close()
		return fmt.Errorf("failed to watch profile directory %s: %w", r.profileDir, err)
	}

	r.fileWatcher = watcher
	r.fileWatchStopCh = make(chan struct{})
	profileFilePath := filepath.Join(r.profileDir, r.NodeName)

	glog.Infof("Started file watcher for PtpConfig files in directory: %s", r.profileDir)

	// Start goroutine to handle file events FIRST
	// This ensures the watcher is active before we check for existing files
	go r.handleFileEvents()

	// Check if the profile file already exists and load it synchronously
	// This ensures profiles are loaded BEFORE mgr.Start() triggers reconciliation
	// fsnotify only watches for changes, not initial state, so we need to handle existing files
	if _, err = os.Stat(profileFilePath); err == nil {
		// File exists - read and update profiles synchronously before controller starts reconciling
		glog.Infof("Profile file already exists at startup: %s, loading profiles synchronously", profileFilePath)
		if readErr := r.loadProfileFileSynchronously(profileFilePath); readErr != nil {
			glog.Warningf("Failed to load profile file at startup: %v (will retry on file change)", readErr)
		} else {
			glog.Info("Successfully loaded initial profiles from file")
		}
	} else if !os.IsNotExist(err) {
		// Some other error (permissions, etc.)
		glog.Warningf("Failed to check if profile file exists: %v", err)
	}

	return nil
}

// handleFileEvents processes profile file changes.
func (r *HardwareConfigReconciler) handleFileEvents() {
	defer func() {
		r.fileWatchMutex.Lock()
		if r.fileWatcher != nil {
			r.fileWatcher.Close()
			r.fileWatcher = nil
		}
		r.fileWatchMutex.Unlock()
	}()

	profileFilePath := filepath.Join(r.profileDir, r.NodeName)

	for {
		select {
		case event, ok := <-r.fileWatcher.Events:
			if !ok {
				glog.Error("File watcher events channel closed")
				return
			}

			// Only process events for the node's profile file
			if !strings.HasSuffix(event.Name, r.NodeName) {
				continue
			}

			// Process write/create events (file updates)
			if event.Op&(fsnotify.Write|fsnotify.Create) != 0 {
				// Verify it's the exact file we care about
				if event.Name == profileFilePath {
					glog.Infof("PtpConfig profile file changed: %s (op: %s), loading profiles", event.Name, event.Op.String())
					if err := r.loadProfileFileSynchronously(profileFilePath); err != nil {
						glog.Errorf("Failed to load profile file after change: %v", err)
					}
				}
			}

		case err, ok := <-r.fileWatcher.Errors:
			if !ok {
				glog.Error("File watcher errors channel closed")
				return
			}
			glog.Errorf("File watcher error: %v", err)

		case <-r.fileWatchStopCh:
			glog.Info("File watcher stopped")
			return
		}
	}
}

// loadProfileFileSynchronously reads the profile file and updates ConfigUpdate synchronously.
// This is used at startup to ensure profiles are loaded before mgr.Start() triggers reconciliation.
func (r *HardwareConfigReconciler) loadProfileFileSynchronously(profileFilePath string) error {
	// Read the profile file
	nodeProfilesJSON, err := os.ReadFile(profileFilePath)
	if err != nil {
		return fmt.Errorf("failed to read profile file %s: %w", profileFilePath, err)
	}

	if err = r.ConfigUpdate.UpdateConfig(nodeProfilesJSON, false); err != nil {
		return fmt.Errorf("failed to update config from profile file: %w", err)
	}
	glog.Infof("Successfully loaded profiles from file: %s", profileFilePath)
	return nil
}

func (r *HardwareConfigReconciler) scheduleStatusSync() {
	r.statusSyncMutex.Lock()
	defer r.statusSyncMutex.Unlock()
	if r.statusSyncTimer != nil {
		r.statusSyncTimer.Stop()
	}
	r.statusSyncTimer = time.AfterFunc(500*time.Millisecond, r.runStatusSync)
}

func (r *HardwareConfigReconciler) runStatusSync() {
	ctx := context.Background()
	_, err := r.Reconcile(ctx, reconcile.Request{})
	if err != nil {
		glog.Errorf("Failed to sync HardwareConfig source status: %v", err)
	}
}
