package staging

import (
	"fmt"
	"regexp"
	"strings"
)

// shockImageScheme is the only accepted spelling of a Shock image
// reference's scheme.
const shockImageScheme = "shock://"

// shockImageNodePattern is a Shock node id as an image reference names it:
// a UUID in lower case (Shock's own form), so one node has one spelling.
var shockImageNodePattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// IsShockImageRef reports whether ref is meant as a Shock image reference:
// it starts with "shock://" in any letter case. Only
// ParseShockImageRef decides whether it is a valid one.
func IsShockImageRef(ref string) bool {
	return len(ref) >= len(shockImageScheme) && strings.EqualFold(ref[:len(shockImageScheme)], shockImageScheme)
}

// ParseShockImageRef parses a container image stored as a Shock node:
// exactly "shock://<host>/node/<uuid>", the scheme in lower case, the host
// required ("host" or "host:port", checked and normalised by
// NormalizeShockHost, so the reference means the same node on every
// worker), the node id a lower-case UUID, and nothing else: no query,
// fragment, userinfo, percent-encoding or further path. It returns the
// normalised host and the node id. Unlike the staging parser (parseShockURI)
// there is no default host and no other form.
func ParseShockImageRef(ref string) (host, nodeID string, err error) {
	rest, ok := strings.CutPrefix(ref, shockImageScheme)
	if !ok {
		return "", "", fmt.Errorf("shock image reference %q: must start with %q (lower case)", ref, shockImageScheme)
	}
	if i := strings.IndexAny(rest, "?#@%\\"); i >= 0 {
		return "", "", fmt.Errorf("shock image reference %q: %q is not allowed (no query, fragment, userinfo or escapes)", ref, rest[i])
	}
	rawHost, node, ok := strings.Cut(rest, "/node/")
	if !ok || rawHost == "" {
		return "", "", fmt.Errorf("shock image reference %q: must be shock://<host>/node/<uuid> (the host is required)", ref)
	}
	if !shockImageNodePattern.MatchString(node) {
		return "", "", fmt.Errorf("shock image reference %q: node id %q is not a lower-case UUID", ref, node)
	}
	host, err = NormalizeShockHost(rawHost)
	if err != nil {
		return "", "", fmt.Errorf("shock image reference %q: %w", ref, err)
	}
	return host, node, nil
}
