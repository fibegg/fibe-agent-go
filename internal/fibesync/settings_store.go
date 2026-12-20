package fibesync

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/google/uuid"
)

// SyncType identifies one of the three per-conversation sync channels.
type SyncType string

const (
	SyncTypeMessages        SyncType = "messages"
	SyncTypeActivity        SyncType = "activity"
	SyncTypeProviderTraffic SyncType = "provider_traffic"
)

// FibeSyncSettings is the persisted schema for fibe-sync-settings.json.
type FibeSyncSettings struct {
	Messages           bool `json:"messages"`
	Activity           bool `json:"activity"`
	RawProviders       bool `json:"rawProviders"`
	RawProviderCapture bool `json:"rawProviderCapture"`
}

// FibeSyncSettingsPatch carries optional boolean overrides for PATCH /api/fibe-sync-settings.
type FibeSyncSettingsPatch struct {
	Messages           *bool `json:"messages,omitempty"`
	Activity           *bool `json:"activity,omitempty"`
	RawProviders       *bool `json:"rawProviders,omitempty"`
	RawProviderCapture *bool `json:"rawProviderCapture,omitempty"`
}

// SettingsStoreConfig supplies the data directory and default sync toggle to FibeSyncSettingsStore.
type SettingsStoreConfig interface {
	GetConversationDataDir() string
	IsFibeSyncEnabled() bool
}

// ParseSettingsPatch decodes a JSON object and keeps only boolean values for known fields,
// silently ignoring unknown keys or non-boolean values (matching sanitizePatch in TS).
func ParseSettingsPatch(raw []byte) (FibeSyncSettingsPatch, error) {
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		return FibeSyncSettingsPatch{}, err
	}
	var patch FibeSyncSettingsPatch
	if v, ok := fields["messages"].(bool); ok {
		patch.Messages = &v
	}
	if v, ok := fields["activity"].(bool); ok {
		patch.Activity = &v
	}
	if v, ok := fields["rawProviders"].(bool); ok {
		patch.RawProviders = &v
	}
	if v, ok := fields["rawProviderCapture"].(bool); ok {
		patch.RawProviderCapture = &v
	}
	return patch, nil
}

// FibeSyncSettingsStore manages atomic persistence of fibe-sync-settings.json.
type FibeSyncSettingsStore struct {
	mu                 sync.RWMutex
	filePath           string
	defaultSyncEnabled func() bool
	settings           FibeSyncSettings
}

// NewSettingsStore creates a store backed by <config.GetConversationDataDir()>/fibe-sync-settings.json.
func NewSettingsStore(cfg SettingsStoreConfig) (*FibeSyncSettingsStore, error) {
	return NewSettingsStoreWithDir(cfg.GetConversationDataDir(), cfg.IsFibeSyncEnabled)
}

// NewSettingsStoreWithDir creates a store backed by <dataDir>/fibe-sync-settings.json.
func NewSettingsStoreWithDir(dataDir string, defaultSyncEnabled func() bool) (*FibeSyncSettingsStore, error) {
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return nil, err
	}
	if defaultSyncEnabled == nil {
		defaultSyncEnabled = func() bool { return false }
	}
	s := &FibeSyncSettingsStore{
		filePath:           filepath.Join(dataDir, "fibe-sync-settings.json"),
		defaultSyncEnabled: defaultSyncEnabled,
	}
	s.settings = s.load()
	return s, nil
}

// Get returns a snapshot of the current settings.
func (s *FibeSyncSettingsStore) Get() FibeSyncSettings {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.settings
}

// Update merges patch into the current settings, atomically persists them, and updates memory
// only if persistence succeeds.
func (s *FibeSyncSettingsStore) Update(patch FibeSyncSettingsPatch) (FibeSyncSettings, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := applyPatch(s.settings, patch)
	if err := s.persist(next); err != nil {
		return FibeSyncSettings{}, err
	}
	s.settings = next
	return next, nil
}

// UpdateFromJSON parses a raw PATCH body (ignoring unknown or non-boolean fields) and persists it.
func (s *FibeSyncSettingsStore) UpdateFromJSON(raw []byte) (FibeSyncSettings, error) {
	patch, err := ParseSettingsPatch(raw)
	if err != nil {
		return FibeSyncSettings{}, err
	}
	return s.Update(patch)
}

// IsEnabled reports whether the given sync channel is enabled.
func (s *FibeSyncSettingsStore) IsEnabled(syncType SyncType) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	switch syncType {
	case SyncTypeMessages:
		return s.settings.Messages
	case SyncTypeActivity:
		return s.settings.Activity
	default:
		return s.settings.RawProviders
	}
}

func (s *FibeSyncSettingsStore) defaults() FibeSyncSettings {
	syncEnabled := s.defaultSyncEnabled()
	return FibeSyncSettings{
		Messages:           syncEnabled,
		Activity:           syncEnabled,
		RawProviders:       syncEnabled,
		RawProviderCapture: os.Getenv("PROVIDER_TRAFFIC_CAPTURE") == "true",
	}
}

func (s *FibeSyncSettingsStore) load() FibeSyncSettings {
	def := s.defaults()
	raw, err := os.ReadFile(s.filePath)
	if err != nil {
		return def
	}
	patch, err := ParseSettingsPatch(raw)
	if err != nil {
		return def
	}
	return applyPatch(def, patch)
}

func applyPatch(base FibeSyncSettings, patch FibeSyncSettingsPatch) FibeSyncSettings {
	next := base
	if patch.Messages != nil {
		next.Messages = *patch.Messages
	}
	if patch.Activity != nil {
		next.Activity = *patch.Activity
	}
	if patch.RawProviders != nil {
		next.RawProviders = *patch.RawProviders
	}
	if patch.RawProviderCapture != nil {
		next.RawProviderCapture = *patch.RawProviderCapture
	}
	return next
}

func (s *FibeSyncSettingsStore) persist(settings FibeSyncSettings) error {
	data, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return err
	}
	tmpPath := fmt.Sprintf("%s.%s.tmp", s.filePath, uuid.NewString())
	f, err := os.OpenFile(tmpPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	writeErr := func() error {
		if _, err := f.Write(data); err != nil {
			return err
		}
		return f.Close()
	}()
	if writeErr != nil {
		_ = f.Close()
		if rmErr := os.Remove(tmpPath); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			return fmt.Errorf("Settings write and temporary state cleanup failed: %w; cleanup: %v", writeErr, rmErr)
		}
		return writeErr
	}
	if err := os.Rename(tmpPath, s.filePath); err != nil {
		if rmErr := os.Remove(tmpPath); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			return fmt.Errorf("Settings write and temporary state cleanup failed: %w; cleanup: %v", err, rmErr)
		}
		return err
	}
	return nil
}

// CaptureReconciler reconciles live MITM proxy capture state with persisted settings.
type CaptureReconciler interface {
	SetCaptureEnabled(ctx context.Context, enabled bool) error
}

// SettingsController serializes PATCH /api/fibe-sync-settings transitions with proxy reconciliation
// and rollback on persistence failure, matching fibe-sync-settings.controller.ts.
type SettingsController struct {
	mu    sync.Mutex
	store *FibeSyncSettingsStore
	proxy CaptureReconciler
}

// NewSettingsController creates a SettingsController coordinating store and proxy.
func NewSettingsController(store *FibeSyncSettingsStore, proxy CaptureReconciler) *SettingsController {
	return &SettingsController{store: store, proxy: proxy}
}

// GetSettings returns the current persisted settings.
func (c *SettingsController) GetSettings() FibeSyncSettings {
	return c.store.Get()
}

// UpdateSettings reconciles proxy capture state first, then persists settings, rolling back
// proxy state if persistence fails.
func (c *SettingsController) UpdateSettings(ctx context.Context, patch FibeSyncSettingsPatch) (FibeSyncSettings, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	before := c.store.Get()
	desired := before.RawProviderCapture
	if patch.RawProviderCapture != nil {
		desired = *patch.RawProviderCapture
	}
	if c.proxy != nil {
		// Reconcile even an unchanged saved bit: a prior startup may have failed.
		if err := c.proxy.SetCaptureEnabled(ctx, desired); err != nil {
			return FibeSyncSettings{}, err
		}
	}
	updated, err := c.store.Update(patch)
	if err != nil {
		if c.proxy != nil {
			if rbErr := c.proxy.SetCaptureEnabled(ctx, before.RawProviderCapture); rbErr != nil {
				return FibeSyncSettings{}, errors.New("Capture settings could not be persisted or restored; retry required")
			}
		}
		return FibeSyncSettings{}, err
	}
	return updated, nil
}
