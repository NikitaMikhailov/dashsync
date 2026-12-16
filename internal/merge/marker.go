package merge

import (
	"fmt"
	"hash/fnv"
	"net/url"
	"strconv"
	"strings"

	"github.com/goccy/go-yaml/ast"
	"github.com/goccy/go-yaml/lexer"
	"github.com/goccy/go-yaml/token"
)

// markerPrefix identifies a comment as dashsync's own, distinguishing it
// from any comment a human happened to leave on the same entry.
const markerPrefix = "dashsync:managed"

// marker is the parsed form of a "# dashsync:managed id=... host=...
// content=..." comment: dashsync's only way of recognizing, on a later
// run, which YAML list entries it generated versus which ones a human
// wrote by hand.
type marker struct {
	id string // model.Service.ID — identifies *which* service this is
	// host is the model.Source.Host the entry was discovered on, so a run
	// that couldn't reach that host knows not to remove it (ADR 013).
	// Empty for a marker written before host= existed, or for a service
	// with no source host.
	host    string
	content string // fingerprint of what dashsync wrote for it last time
}

// buildMarker renders a marker comment for one managed entry. host is
// path-escaped because host names are free-form config and the marker is
// split on whitespace when parsed; an empty host is left out entirely.
func buildMarker(id, host, content string) *ast.CommentGroupNode {
	hostField := ""
	if host != "" {
		hostField = " host=" + url.PathEscape(host)
	}
	text := fmt.Sprintf("# %s id=%s%s content=%s\n", markerPrefix, id, hostField, content)

	var toks []*token.Token
	for _, t := range lexer.Tokenize(text) {
		if t.Type == token.CommentType {
			toks = append(toks, t)
		}
	}
	return ast.CommentGroup(toks)
}

// parseMarker reads a marker back out of a comment attached to a sequence
// entry. ok is false for a nil, malformed, or foreign comment — anything
// that isn't unambiguously a marker dashsync itself would have written, so
// a human's own comment on an entry is never mistaken for one and treated
// as unmanaged instead.
func parseMarker(cg *ast.CommentGroupNode) (marker, bool) {
	if cg == nil {
		return marker{}, false
	}

	line := strings.TrimSpace(cg.String())
	line = strings.TrimLeft(line, "#")
	line = strings.TrimSpace(line)

	rest, ok := strings.CutPrefix(line, markerPrefix)
	if !ok {
		return marker{}, false
	}

	var m marker
	for _, field := range strings.Fields(rest) {
		key, value, hasEquals := strings.Cut(field, "=")
		if !hasEquals {
			continue
		}
		switch key {
		case "id":
			m.id = value
		case "host":
			// A host= that won't unescape (hand-mangled) is treated as
			// missing, not as a reason to disown the entry: disowning it
			// would make the next run add the service a second time. The
			// next run rewrites it, the same as a legacy marker.
			if host, err := url.PathUnescape(value); err == nil {
				m.host = host
			}
		case "content":
			m.content = value
		}
	}
	if m.id == "" || m.content == "" {
		return marker{}, false
	}
	return m, true
}

// contentHash fingerprints rendered entry bytes for hand-edit detection.
// It only needs to resist an accidental match, not a deliberate one — a
// human editing a services.yaml file isn't an adversary — so a fast
// non-cryptographic hash is the right tool, not sha256.
func contentHash(b []byte) string {
	h := fnv.New32a()
	_, _ = h.Write(b) // hash.Hash.Write never returns an error
	return strconv.FormatUint(uint64(h.Sum32()), 16)
}
