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
// Shock host (normalised): it registered artifact_fetch true and lists host
// among its shock_hosts. A worker that reported neither (nil, an older
// worker) cannot.
func (w *Worker) CanFetchImageFrom(host string) bool {
	return w.ArtifactFetch != nil && *w.ArtifactFetch && slices.Contains(w.ShockHosts, host)
}
