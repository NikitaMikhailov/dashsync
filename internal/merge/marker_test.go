package merge

import "testing"

func TestMarker_RoundTripsAwkwardHostNames(t *testing.T) {
	t.Parallel()

	for _, host := range []string{"", "local", "nas box", "a=b", "100%", "ünïcode", "x#y"} {
		got, ok := parseMarker(buildMarker("abc123", host, "deadbeef"))
		if !ok {
			t.Errorf("host %q: marker did not parse back", host)
			continue
		}
		want := marker{id: "abc123", host: host, content: "deadbeef"}
		if got != want {
			t.Errorf("host %q: round trip = %+v, want %+v", host, got, want)
		}
	}
}

func TestParseMarker_LegacyWithoutHost(t *testing.T) {
	t.Parallel()

	got, ok := parseMarker(buildMarker("abc123", "", "deadbeef"))
	if !ok || got.host != "" || got.id != "abc123" {
		t.Errorf("parseMarker = %+v, %v; want id only, no host", got, ok)
	}
}
