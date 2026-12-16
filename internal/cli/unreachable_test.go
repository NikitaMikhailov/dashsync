package cli

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/NikitaMikhailov/dashsync/internal/discovery"
	"github.com/NikitaMikhailov/dashsync/internal/model"
)

func TestAggregateHostResults_WarningCarriesTheFailedHostName(t *testing.T) {
	t.Parallel()

	_, warnings, err := aggregateHostResults([]discovery.HostResult{
		{Host: "pi", Err: errors.New("connection refused")},
		{Host: "nas", Services: []model.Service{{Name: "jellyfin", Group: "Media"}}},
	})
	if err != nil {
		t.Fatalf("aggregateHostResults() error = %v, want nil", err)
	}
	got := unreachableHosts(warnings)
	if len(got) != 1 || !got["pi"] {
		t.Errorf("unreachableHosts = %v, want exactly {pi}", got)
	}
}

func TestHostError_UnwrapsToTheUnderlyingError(t *testing.T) {
	t.Parallel()

	underlying := errors.New("connection refused")
	_, warnings, _ := aggregateHostResults([]discovery.HostResult{
		{Host: "pi", Err: underlying},
		{Host: "nas"},
	})
	if len(warnings) != 1 || !errors.Is(warnings[0], underlying) {
		t.Errorf("warnings = %v, want one that errors.Is the underlying error", warnings)
	}
	if !strings.Contains(warnings[0].Error(), `host "pi"`) {
		t.Errorf("warning = %q, want it to name the host", warnings[0])
	}
}

func TestUnreachableHosts_IgnoresWarningsThatNameNoHost(t *testing.T) {
	t.Parallel()

	if got := unreachableHosts([]error{errors.New("something else")}); len(got) != 0 {
		t.Errorf("unreachableHosts = %v, want empty", got)
	}
}

func TestSyncCmd_KeepsEntriesOfAHostThatFailedThisRun(t *testing.T) {
	t.Parallel()

	out := filepath.Join(t.TempDir(), "services.yaml")
	jelly := model.Service{ID: "id1", Name: "Jellyfin", Group: "Media", URL: "http://j", Source: model.Source{Host: "nas", Container: "jellyfin"}}
	adguard := model.Service{ID: "id2", Name: "AdGuard", Group: "Network", URL: "http://a", Source: model.Source{Host: "pi", Container: "adguard"}}

	run := func(discover discoverFunc) string {
		t.Helper()
		cmd := newSyncCmd(discover)
		cmd.SetArgs([]string{"--output-path", out, "--dry-run=false"})
		var stdout bytes.Buffer
		cmd.SetOut(&stdout)
		cmd.SetErr(&bytes.Buffer{})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("Execute() = %v, want nil", err)
		}
		return stdout.String()
	}

	run(func(context.Context, string, string) ([]model.Service, []error, error) {
		return []model.Service{jelly, adguard}, nil, nil
	})
	summary := run(func(context.Context, string, string) ([]model.Service, []error, error) {
		return []model.Service{jelly}, []error{&hostError{host: "pi", err: errors.New("connection refused")}}, nil
	})

	got, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), "AdGuard") {
		t.Errorf("AdGuard was removed although its host was only unreachable:\n%s", got)
	}
	if !strings.Contains(summary, "no changes") {
		t.Errorf("summary = %q, want no changes", summary)
	}
}
