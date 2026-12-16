package merge_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/NikitaMikhailov/dashsync/internal/merge"
	"github.com/NikitaMikhailov/dashsync/internal/model"
	"github.com/NikitaMikhailov/dashsync/internal/render/homepage"
)

func onHost(host, id, name, group string) model.Service {
	return model.Service{
		ID: id, Name: name, Group: group, URL: "http://" + name,
		Source: model.Source{Host: host, Container: name},
	}
}

func TestMerge_MarkerRecordsSourceHost(t *testing.T) {
	t.Parallel()

	out := seed(t, onHost("nas box", "id1", "Jellyfin", "Media"))
	if !strings.Contains(string(out), "host=nas%20box") {
		t.Errorf("marker does not record the (escaped) source host:\n%s", out)
	}
}

func TestMerge_KeepsEntriesOfUnreachableHost(t *testing.T) {
	t.Parallel()

	existing := seed(t,
		onHost("nas", "id1", "Jellyfin", "Media"),
		onHost("pi", "id2", "AdGuard", "Network"),
	)
	// "pi" couldn't be reached this run: only nas's service is discovered.
	desired := model.GroupServices([]model.Service{onHost("nas", "id1", "Jellyfin", "Media")})

	out, changes, err := merge.Merge(existing, desired, homepage.New(), merge.Options{UnreachableHosts: map[string]bool{"pi": true}})
	if err != nil {
		t.Fatalf("Merge() error = %v, want nil", err)
	}
	if !strings.Contains(string(out), "AdGuard") {
		t.Errorf("entry from the unreachable host was removed:\n%s", out)
	}
	if len(changes) != 0 {
		t.Errorf("changes = %+v, want none: nothing about the reachable host changed", changes)
	}
	if string(out) != string(existing) {
		t.Errorf("file changed although nothing should have:\n--- before\n%s--- after\n%s", existing, out)
	}
}

func TestMerge_StillRemovesGoneServiceOfReachableHost(t *testing.T) {
	t.Parallel()

	existing := seed(t,
		onHost("nas", "id1", "Jellyfin", "Media"),
		onHost("nas", "id3", "Sonarr", "Media"),
		onHost("pi", "id2", "AdGuard", "Network"),
	)
	desired := model.GroupServices([]model.Service{onHost("nas", "id1", "Jellyfin", "Media")})

	out, changes, err := merge.Merge(existing, desired, homepage.New(), merge.Options{UnreachableHosts: map[string]bool{"pi": true}})
	if err != nil {
		t.Fatalf("Merge() error = %v, want nil", err)
	}
	if strings.Contains(string(out), "Sonarr") {
		t.Errorf("service that disappeared from a reachable host was kept:\n%s", out)
	}
	if !strings.Contains(string(out), "AdGuard") {
		t.Errorf("entry from the unreachable host was removed:\n%s", out)
	}
	if len(changes) != 1 || changes[0].Kind != merge.Removed || changes[0].ServiceID != "id3" {
		t.Errorf("changes = %+v, want exactly Sonarr (id3) removed", changes)
	}
}

func TestMerge_LegacyMarkerGetsHostOnceAndThenSettles(t *testing.T) {
	t.Parallel()

	svc := onHost("nas", "id1", "Jellyfin", "Media")
	// A file written before markers carried host=: same entry, marker
	// without the field.
	legacy := strings.Replace(string(seed(t, svc)), " host=nas", "", 1)
	if strings.Contains(legacy, "host=") {
		t.Fatalf("fixture still has a host field:\n%s", legacy)
	}

	groups := model.GroupServices([]model.Service{svc})
	out, changes, err := merge.Merge([]byte(legacy), groups, homepage.New(), merge.Options{})
	if err != nil {
		t.Fatalf("Merge() error = %v, want nil", err)
	}
	if !strings.Contains(string(out), "host=nas") {
		t.Errorf("legacy marker was not upgraded:\n%s", out)
	}
	if len(changes) != 1 || changes[0].Kind != merge.Updated {
		t.Errorf("changes = %+v, want one Updated change for the marker upgrade", changes)
	}

	out2, changes2, err := merge.Merge(out, groups, homepage.New(), merge.Options{})
	if err != nil {
		t.Fatalf("second Merge() error = %v, want nil", err)
	}
	if len(changes2) != 0 || string(out2) != string(out) {
		t.Errorf("second run not idempotent: changes = %+v", changes2)
	}
}

func TestMerge_LegacyMarkerUpgradeKeepsHandEditDetection(t *testing.T) {
	t.Parallel()

	svc := onHost("nas", "id1", "Jellyfin", "Media")
	legacy := strings.Replace(string(seed(t, svc)), " host=nas", "", 1)
	edited := strings.Replace(legacy, "href: http://Jellyfin", "href: http://hand-edited", 1)

	groups := model.GroupServices([]model.Service{svc})
	out, changes, err := merge.Merge([]byte(edited), groups, homepage.New(), merge.Options{})
	if err != nil {
		t.Fatalf("Merge() error = %v, want nil", err)
	}
	if !strings.Contains(string(out), "hand-edited") {
		t.Errorf("hand edit was not preserved:\n%s", out)
	}
	if len(changes) != 1 || changes[0].Kind != merge.Conflict {
		t.Errorf("changes = %+v, want one Conflict", changes)
	}
	// Still a conflict on the next run: upgrading the marker must not have
	// re-fingerprinted the hand-edited content as dashsync's own.
	_, changes2, err := merge.Merge(out, groups, homepage.New(), merge.Options{})
	if err != nil {
		t.Fatalf("second Merge() error = %v, want nil", err)
	}
	if len(changes2) != 1 || changes2[0].Kind != merge.Conflict {
		t.Errorf("second run changes = %+v, want the Conflict to persist", changes2)
	}
}

func TestMerge_LegacyMarkerOfUnreachableHostIsStillRemoved(t *testing.T) {
	t.Parallel()

	// Without host= there's no way to know the entry came from the
	// unreachable host, so it falls back to the old behavior.
	legacy := strings.Replace(string(seed(t, onHost("pi", "id2", "AdGuard", "Network"))), " host=pi", "", 1)

	out, changes, err := merge.Merge([]byte(legacy), nil, homepage.New(), merge.Options{UnreachableHosts: map[string]bool{"pi": true}})
	if err != nil {
		t.Fatalf("Merge() error = %v, want nil", err)
	}
	if strings.Contains(string(out), "AdGuard") || len(changes) != 1 || changes[0].Kind != merge.Removed {
		t.Errorf("changes = %+v, out:\n%s\nwant the unattributable entry removed", changes, out)
	}
}

func TestMerge_MangledHostFieldIsRepairedNotDuplicated(t *testing.T) {
	t.Parallel()

	svc := onHost("nas", "id1", "Jellyfin", "Media")
	mangled := strings.Replace(string(seed(t, svc)), "host=nas", "host=nas%zz", 1)

	out, changes, err := merge.Merge([]byte(mangled), model.GroupServices([]model.Service{svc}), homepage.New(), merge.Options{})
	if err != nil {
		t.Fatalf("Merge() error = %v, want nil", err)
	}
	if n := strings.Count(string(out), "- Jellyfin:"); n != 1 {
		t.Errorf("Jellyfin entry appears %d times, want once:\n%s", n, out)
	}
	if !strings.Contains(string(out), "host=nas ") {
		t.Errorf("mangled host field was not repaired:\n%s", out)
	}
	if len(changes) != 1 || changes[0].Kind != merge.Updated {
		t.Errorf("changes = %+v, want one Updated", changes)
	}
}

func TestMerge_LegacyHandEditedMarkerUnderFailAbortsWithoutWriting(t *testing.T) {
	t.Parallel()

	svc := onHost("nas", "id1", "Jellyfin", "Media")
	legacy := strings.Replace(string(seed(t, svc)), " host=nas", "", 1)
	edited := strings.Replace(legacy, "href: http://Jellyfin", "href: http://hand-edited", 1)

	_, _, err := merge.Merge([]byte(edited), model.GroupServices([]model.Service{svc}), homepage.New(), merge.Options{Conflict: merge.Fail})
	var conflict *merge.ConflictError
	if !errors.As(err, &conflict) {
		t.Errorf("Merge() error = %v, want a *ConflictError", err)
	}
}

func TestMerge_LegacyHandEditedMarkerUnderOverwriteIsRewritten(t *testing.T) {
	t.Parallel()

	svc := onHost("nas", "id1", "Jellyfin", "Media")
	legacy := strings.Replace(string(seed(t, svc)), " host=nas", "", 1)
	edited := strings.Replace(legacy, "href: http://Jellyfin", "href: http://hand-edited", 1)

	groups := model.GroupServices([]model.Service{svc})
	out, changes, err := merge.Merge([]byte(edited), groups, homepage.New(), merge.Options{Conflict: merge.Overwrite})
	if err != nil {
		t.Fatalf("Merge() error = %v, want nil", err)
	}
	if strings.Contains(string(out), "hand-edited") || !strings.Contains(string(out), "host=nas") {
		t.Errorf("entry was not overwritten with a fresh, host-carrying marker:\n%s", out)
	}
	if len(changes) != 1 || changes[0].Kind != merge.Updated {
		t.Errorf("changes = %+v, want one Updated", changes)
	}
	if string(out) != string(seed(t, svc)) {
		t.Errorf("overwritten file differs from a fresh render:\n%s", out)
	}
}

func TestMerge_EscapedHostSurvivesTheFileAndStaysIdempotent(t *testing.T) {
	t.Parallel()

	svc := onHost("100% nas", "id1", "Jellyfin", "Media")
	out := seed(t, svc)
	if !strings.Contains(string(out), "host=100%25%20nas") {
		t.Fatalf("unexpected escaping:\n%s", out)
	}
	groups := model.GroupServices([]model.Service{svc})
	out2, changes, err := merge.Merge(out, groups, homepage.New(), merge.Options{UnreachableHosts: map[string]bool{"100% nas": true}})
	if err != nil {
		t.Fatalf("Merge() error = %v, want nil", err)
	}
	if len(changes) != 0 || string(out2) != string(out) {
		t.Errorf("re-reading the escaped host from the file was not a no-op: changes = %+v", changes)
	}
	// And the parsed host really is the original name: with the service
	// gone and that host unreachable, the entry must be kept.
	kept, _, err := merge.Merge(out, nil, homepage.New(), merge.Options{UnreachableHosts: map[string]bool{"100% nas": true}})
	if err != nil {
		t.Fatalf("Merge() error = %v, want nil", err)
	}
	if !strings.Contains(string(kept), "Jellyfin") {
		t.Errorf("entry of the unreachable escaped host was removed:\n%s", kept)
	}
}
