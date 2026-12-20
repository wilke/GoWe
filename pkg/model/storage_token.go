package model

import (
	"errors"
	"fmt"

	"github.com/me/gowe/internal/tokencrypt"
)

// Storage credential: a service identity (<name>@service.gowe) has no
// provider token, so for Shock staging it submits its own Shock secret with
// the job (POST /api/v1/submissions "storage_token"), bound to ONE Shock host
// ("storage_host"). GoWe stores both with the submission
// (Submission.StorageToken, Submission.StorageHost) and hands them to the
// worker tasks that stage through Shock on that host only
// (StagerOverrides.StorageCredential, StagerOverrides.StorageCredentialHost);
// nothing else ever sees the token.

const (
	// MinStorageTokenLen and MaxStorageTokenLen bound a storage token, in
	// bytes.
	MinStorageTokenLen = 8
	MaxStorageTokenLen = 4096

	// StorageTokenServiceOnly is the reason a caller other than a service
	// identity is refused a storage_token (403).
	StorageTokenServiceOnly = "storage_token is accepted only from a service identity (gowe_svc_ token); users stage with their own provider token"

	// StorageHostRequired is the reason a storage_token without a
	// storage_host is refused (400).
	StorageHostRequired = "storage_host is required with storage_token: the one Shock host (host or host:port) the storage credential may be sent to"

	// StorageHostWithoutToken is the reason a storage_host without a
	// storage_token is refused (400).
	StorageHostWithoutToken = "storage_host is accepted only together with storage_token"

	// ServiceStorageCredentialRefused is the reason a service workflow
	// (gowe:Service) is refused a storage_token at submission (400), and a
	// service step whose submission carries one fails before dispatch.
	ServiceStorageCredentialRefused = "a service workflow (gowe:Service) does not accept a storage_token: a service never gets the storage credential; stage its shock:// data in a batch workflow instead"

	// StorageCredentialMissing is the reason a worker task of a service
	// identity's submission that stages through Shock fails before dispatch
	// when the submission carries no storage credential (never sent, or
	// purged by the secrets retention or DELETE .../secrets).
	StorageCredentialMissing = "the task stages through Shock (shock:// location or output destination), but the service identity's submission has no storage credential: it was never sent or was purged (secrets retention or DELETE /api/v1/submissions/{id}/secrets); submit the job again with storage_token and storage_host"

	// ServiceShockStagingRefused is the reason a service step (gowe:Service)
	// of a service identity's submission that stages through Shock fails
	// before dispatch: submitting again with a storage_token would not help
	// (ServiceStorageCredentialRefused).
	ServiceShockStagingRefused = "a service workflow (gowe:Service) cannot stage through Shock (shock:// location or output destination) with a service identity: a service never gets the storage credential; stage its shock:// data in a batch workflow instead"

	// ServiceShockImageRefused is the reason a service step (gowe:Service)
	// of a service identity's submission whose tool runs a container image
	// stored in Shock fails before dispatch (no storage token; with one:
	// ServiceStorageCredentialRefused).
	ServiceShockImageRefused = "a service identity's gowe:Service cannot yet run a container image stored in Shock: a service never gets the storage credential"
)

// ValidateStorageToken checks the form of a storage token: 8-4096 bytes of
// printable ASCII without white space (0x21-0x7E), not a GoWe service token,
// and not starting with the marker of GoWe's encrypted formats
// (tokencrypt.MarkerPrefix, "enc:"). Messages never contain the value.
func ValidateStorageToken(tok string) error {
	if len(tok) < MinStorageTokenLen || len(tok) > MaxStorageTokenLen {
		return fmt.Errorf("storage_token must be %d to %d bytes long (got %d)", MinStorageTokenLen, MaxStorageTokenLen, len(tok))
	}
	for i := 0; i < len(tok); i++ {
		if c := tok[i]; c < 0x21 || c > 0x7E {
			return fmt.Errorf("storage_token must be printable ASCII without white space (invalid byte at offset %d)", i)
		}
	}
	if LooksLikeServiceToken(tok) {
		return errors.New("storage_token must be the storage service's own secret, not a GoWe service token")
	}
	if tokencrypt.HasMarkerPrefix(tok) {
		return fmt.Errorf("storage_token must not start with %q (the marker of GoWe's encrypted values)", tokencrypt.MarkerPrefix)
	}
	return nil
}
