package fibesync

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSettingsStoreDefaultsSanitizeAndPersist(t *testing.T) {
	t.Setenv("PROVIDER_TRAFFIC_CAPTURE", "true")
	dir := t.TempDir()

	store, err := NewSettingsStoreWithDir(dir, func() bool { return true })
	require.NoError(t, err)
	require.Equal(t, FibeSyncSettings{
		Messages:           true,
		Activity:           true,
		RawProviders:       true,
		RawProviderCapture: true,
	}, store.Get())
	require.True(t, store.IsEnabled(SyncTypeMessages))
	require.True(t, store.IsEnabled(SyncTypeActivity))
	require.True(t, store.IsEnabled(SyncTypeProviderTraffic))

	// Patch with unknown keys and non-boolean values ignores invalid entries.
	updated, err := store.UpdateFromJSON([]byte(`{"messages":"nope","activity":false,"extra":123}`))
	require.NoError(t, err)
	require.True(t, updated.Messages)
	require.False(t, updated.Activity)
	require.False(t, store.IsEnabled(SyncTypeActivity))

	// File mode is 0600.
	info, err := os.Stat(filepath.Join(dir, "fibe-sync-settings.json"))
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	// Reload from disk preserves settings.
	reloaded, err := NewSettingsStoreWithDir(dir, func() bool { return true })
	require.NoError(t, err)
	require.Equal(t, updated, reloaded.Get())

	// Corrupt JSON falls back to defaults.
	require.NoError(t, os.WriteFile(filepath.Join(dir, "fibe-sync-settings.json"), []byte("{corrupt"), 0o600))
	corruptStore, err := NewSettingsStoreWithDir(dir, func() bool { return false })
	require.NoError(t, err)
	require.Equal(t, FibeSyncSettings{
		Messages:           false,
		Activity:           false,
		RawProviders:       false,
		RawProviderCapture: true,
	}, corruptStore.Get())
}

type fakeCaptureReconciler struct {
	enabled  bool
	calls    []bool
	failNext func(desired bool) error
}

func (f *fakeCaptureReconciler) SetCaptureEnabled(_ context.Context, enabled bool) error {
	f.calls = append(f.calls, enabled)
	if f.failNext != nil {
		if err := f.failNext(enabled); err != nil {
			return err
		}
	}
	f.enabled = enabled
	return nil
}

func TestSettingsControllerReconcileAndRollback(t *testing.T) {
	t.Setenv("PROVIDER_TRAFFIC_CAPTURE", "false")
	dir := t.TempDir()
	store, err := NewSettingsStoreWithDir(dir, func() bool { return false })
	require.NoError(t, err)

	proxy := &fakeCaptureReconciler{}
	ctrl := NewSettingsController(store, proxy)

	// Force persistence failure by placing a directory at fibe-sync-settings.json.
	require.NoError(t, os.Mkdir(filepath.Join(dir, "fibe-sync-settings.json"), 0o755))

	tr := true
	_, err = ctrl.UpdateSettings(context.Background(), FibeSyncSettingsPatch{RawProviderCapture: &tr})
	require.Error(t, err)
	require.False(t, store.Get().RawProviderCapture)
	require.False(t, proxy.enabled)
	require.Equal(t, []bool{true, false}, proxy.calls)

	// If rollback also fails, return exact error message.
	proxy.calls = nil
	proxy.failNext = func(desired bool) error {
		if !desired {
			return errors.New("rollback boom")
		}
		return nil
	}
	_, err = ctrl.UpdateSettings(context.Background(), FibeSyncSettingsPatch{RawProviderCapture: &tr})
	require.EqualError(t, err, "Capture settings could not be persisted or restored; retry required")
}

func TestResolveFibeAPIURLAndOwnerContext(t *testing.T) {
	require.Equal(t, "", ResolveFibeAPIURL(""))
	require.Equal(t, "http://localhost:8080", ResolveFibeAPIURL("localhost:8080/"))
	require.Equal(t, "http://fibe.test", ResolveFibeAPIURL("fibe.test"))
	require.Equal(t, "http://api:3000", ResolveFibeAPIURL("api:3000"))
	require.Equal(t, "http://127.0.0.1:8080", ResolveFibeAPIURL("127.0.0.1:8080"))
	require.Equal(t, "https://app.fibe.gg", ResolveFibeAPIURL("app.fibe.gg///"))
	require.Equal(t, "http://app.fibe.gg", ResolveFibeAPIURL("http://app.fibe.gg/"))

	// Empty owner context is allowed.
	ctx, err := ReadOwnerContext(func(string) string { return "" })
	require.NoError(t, err)
	require.Nil(t, ctx)
	require.Nil(t, OwnerProofHeaders(ctx))

	// Valid Team + TeamServicePrincipal context.
	env := map[string]string{
		"FIBE_OWNER_TYPE":            "Team",
		"FIBE_OWNER_ID":              "42",
		"FIBE_PRINCIPAL_TYPE":        "TeamServicePrincipal",
		"FIBE_PRINCIPAL_ID":          "7",
		"FIBE_AUTHORIZATION_VERSION": "2",
	}
	ctx, err = ReadOwnerContext(func(k string) string { return env[k] })
	require.NoError(t, err)
	require.Equal(t, "Team", ctx.OwnerType)
	require.Equal(t, "42", ctx.OwnerID)
	require.Equal(t, 2, ctx.AuthorizationVersion)
	require.Equal(t, map[string]string{
		"X-Fibe-Expected-Owner-Type": "Team",
		"X-Fibe-Expected-Owner-ID":   "42",
	}, OwnerProofHeaders(ctx))

	// Invalid owner / principal / version.
	_, err = ReadOwnerContext(func(k string) string {
		if k == "FIBE_OWNER_TYPE" {
			return "Org"
		}
		if k == "FIBE_OWNER_ID" {
			return "1"
		}
		return ""
	})
	require.EqualError(t, err, "Invalid FIBE owner context")

	_, err = ReadOwnerContext(func(k string) string {
		m := map[string]string{"FIBE_OWNER_TYPE": "Player", "FIBE_OWNER_ID": "1", "FIBE_PRINCIPAL_TYPE": "Bad", "FIBE_PRINCIPAL_ID": "2"}
		return m[k]
	})
	require.EqualError(t, err, "Invalid FIBE principal context")

	_, err = ReadOwnerContext(func(k string) string {
		m := map[string]string{"FIBE_OWNER_TYPE": "Player", "FIBE_OWNER_ID": "1", "FIBE_AUTHORIZATION_VERSION": "9"}
		return m[k]
	})
	require.EqualError(t, err, "Invalid FIBE authorization version")
}
