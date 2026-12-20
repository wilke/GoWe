// Package runtimearg checks strings from a tool or job document before they
// are placed into a container runtime option (docker / apptainer argv), so a
// value can never be split into further option fields or read as a flag.
package runtimearg

import (
	"fmt"
	"path/filepath"
	"strings"
	"unicode"
)

// MountValue checks a path used as the value of a --mount field
// ("type=bind,source=<p>,target=<p>"): both runtimes split that option on
// commas and treat double quotes specially, so a path containing ",", '"',
// a newline, a carriage return or a NUL byte is refused, as is an empty one.
func MountValue(p string) error {
	if p == "" {
		return fmt.Errorf("empty mount path")
	}
	if i := strings.IndexAny(p, ",\"\n\r\x00"); i >= 0 {
		return fmt.Errorf("mount path %q contains %q, which the container runtime's mount syntax would split on", p, p[i])
	}
	return nil
}

// BindValue checks a path used in a colon-separated spec (docker -v,
// apptainer --bind / --home "src:dst"): MountValue's rules plus ":".
func BindValue(p string) error {
	if err := MountValue(p); err != nil {
		return err
	}
	if strings.Contains(p, ":") {
		return fmt.Errorf("mount path %q contains ':', which the container runtime's bind syntax would split on", p)
	}
	return nil
}

// Image checks an image reference placed as a positional argument: it must
// not be empty, must not start with "-", which the runtime would parse as
// an option, and must not contain white space or a control character, which
// no registry reference or image file name GoWe resolves has. It must not
// contain "://": the runtimes read such a reference as a transport
// ("docker://", "shock://", ...), and GoWe adds the transport itself (a
// Shock image is fetched by the worker and only its local file path is
// launched). A relative ".sif" name (resolved below the worker's
// --image-dir) must stay below that directory: no ".." leaving it.
func Image(ref string) error {
	if ref == "" {
		return fmt.Errorf("empty container image")
	}
	if strings.HasPrefix(ref, "-") {
		return fmt.Errorf("container image %q starts with '-'", ref)
	}
	if strings.IndexFunc(ref, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
		return fmt.Errorf("container image %q contains white space or a control character", ref)
	}
	if strings.Contains(ref, "://") {
		return fmt.Errorf("container image %q contains \"://\": a transport or URL is never passed to the container runtime", ref)
	}
	if strings.HasSuffix(ref, ".sif") && !filepath.IsAbs(ref) && !filepath.IsLocal(ref) {
		return fmt.Errorf("container image %q leaves the image directory", ref)
	}
	return nil
}

// ApptainerEnv returns the value of an apptainer --env option for kv
// ("NAME=value"). Apptainer reads --env as a string-to-string map: with
// exactly one "=" the whole value is taken with surrounding double quotes
// trimmed; with more than one it is read as a CSV record, so a comma would
// start another variable. Such a kv containing ",", '"' or a line break is
// written as one quoted CSV field (checked against apptainer 1.6). A kv
// with one "=" that starts or ends with a double quote cannot be expressed
// and is refused. Errors name only the variable, never its value.
func ApptainerEnv(kv string) (string, error) {
	name, _, _ := strings.Cut(kv, "=")
	if strings.ContainsRune(kv, 0) {
		return "", fmt.Errorf("environment variable %q contains a NUL byte", name)
	}
	if strings.Count(kv, "=") <= 1 {
		if strings.HasPrefix(kv, `"`) || strings.HasSuffix(kv, `"`) {
			return "", fmt.Errorf("environment variable %q: a value starting or ending with '\"' cannot be passed to apptainer", name)
		}
		return kv, nil
	}
	if !strings.ContainsAny(kv, ",\"\n\r") {
		return kv, nil
	}
	return `"` + strings.ReplaceAll(kv, `"`, `""`) + `"`, nil
}
