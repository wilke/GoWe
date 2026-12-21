package model

import "slices"

// ImageSpec is a tool's container image stored as a Shock node: the
// DockerRequirement.dockerPull "shock://<host>/node/<uuid>" together with
// the tool's gowe:Image hint (sha256, size_bytes). The scheduler builds it
// at dispatch from the final merged tool (RuntimeHints.Image); CheckoutTask
// offers such a task only to a worker that can fetch from Host
// (Worker.CanFetchImageFrom).
type ImageSpec struct {
	// Host is the Shock host, normalised (staging.NormalizeShockHost).
	Host string `json:"host"`
	// NodeID is the Shock node id (a lower-case UUID).
	NodeID string `json:"node_id"`
	// SHA256 is the image file's SHA-256 (64 lower-case hex digits).
	SHA256 string `json:"sha256"`
	// SizeBytes is the image file's size in bytes; 0 = not stated.
	SizeBytes int64 `json:"size_bytes,omitempty"`
}

// CanFetchImageFrom reports whether w can fetch a container image from the
// Shock host (normalised): CanFetchArtifact(ArtifactFormatSIF, host). A
// worker that reported neither artifact_fetch nor its hosts (nil, an older
// worker) cannot.
func (w *Worker) CanFetchImageFrom(host string) bool {
	return w.CanFetchArtifact(ArtifactFormatSIF, host)
}

// EffectiveArtifactFormats returns the artifact formats w can fetch: the
// reported ArtifactFormats when not nil; else [sif] when it registered
// artifact_fetch true (a worker older than the field fetches container
// images only); else none.
func (w *Worker) EffectiveArtifactFormats() []string {
	if w.ArtifactFormats != nil {
		return w.ArtifactFormats
	}
	if w.ArtifactFetch != nil && *w.ArtifactFetch {
		return []string{ArtifactFormatSIF}
	}
	return nil
}

// CanFetchArtifact reports whether w can fetch an artifact of format from
// the Shock host (normalised): it registered artifact_fetch true, lists host
// among its shock_hosts, and format is among its effective formats.
func (w *Worker) CanFetchArtifact(format, host string) bool {
	return w.ArtifactFetch != nil && *w.ArtifactFetch && slices.Contains(w.ShockHosts, host) &&
		slices.Contains(w.EffectiveArtifactFormats(), format)
}
