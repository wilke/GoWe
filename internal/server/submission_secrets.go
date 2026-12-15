package server

import (
	"fmt"
	"sort"

	"github.com/me/gowe/internal/ui"
	"github.com/me/gowe/pkg/model"
)

// The secrets of a new submission, prepared once for both front ends: the
// REST route (handleCreateSubmission) and the web submission form (through
// ui.SubmissionSecrets, which *Server implements).

var _ ui.SubmissionSecrets = (*Server)(nil)

// PrepareSecrets validates the supplied secrets map and the retention policy
// (empty: the server default, --secrets-retention), and moves the value of
// every input of wf declared secret (cwltool:Secrets) out of inputs into the
// secrets, replacing it in inputs with model.SecretInputPlaceholder. A
// declared input not in inputs is left alone. inputs is changed in place;
// supplied may be reused for the result. A refusal is a validation error
// (400) and leaves inputs unchanged.
func (s *Server) PrepareSecrets(wf *model.Workflow, inputs map[string]any, supplied map[string]string, retention string) (*ui.PreparedSecrets, *model.APIError) {
	if err := model.ValidateSecrets(supplied); err != nil {
		return nil, model.NewValidationError(err.Error())
	}

	// secrets_retention: empty means "use the server default"
	// (--secrets-retention, see server.WithSecretsRetention); an explicit
	// value (including "keep", used by dev/demo tenants for reproducible
	// debugging) always wins. Persist the normalized String() form so later
	// reads never have to re-parse a client-supplied spelling.
	if retention == "" {
		retention = s.secretsRetention.String()
	}
	retentionPolicy, err := model.ParseSecretsRetention(retention)
	if err != nil {
		return nil, &model.APIError{Code: model.ErrValidation, Message: err.Error()}
	}

	// SecretNameForInput derives a name by collapsing every character
	// outside [A-Z0-9] to '_', so distinct input ids (e.g. "pw-1" and
	// "pw_1") — or an input id and a user-supplied secrets key — can
	// collide on the same derived name. Detect that up front, before
	// mutating secrets/inputs below, and refuse the submission rather than
	// let one value silently overwrite another (#260 M12).
	derivedFrom := make(map[string]string, len(wf.SecretInputs)) // derived name -> input id that claimed it
	for _, id := range wf.SecretInputs {
		v, ok := inputs[id]
		if !ok {
			continue // optional input, not supplied: nothing to derive.
		}
		if _, isStr := v.(string); !isStr {
			return nil, model.NewValidationError("declared secret input must be a string value",
				model.FieldError{Field: id, Message: "input is declared secret via cwltool:Secrets and must be a string"})
		}
		derived := model.SecretNameForInput(id)
		if other, taken := derivedFrom[derived]; taken {
			msg := fmt.Sprintf("declared secret inputs %q and %q both derive secret name %q",
				other, id, derived)
			return nil, model.NewValidationError(msg, model.FieldError{Field: id, Message: msg})
		}
		derivedFrom[derived] = id
		if _, exists := supplied[derived]; exists {
			msg := fmt.Sprintf("declared secret input %q derives secret name %q, which is also a key in the supplied secrets map",
				id, derived)
			return nil, model.NewValidationError(msg, model.FieldError{Field: id, Message: msg})
		}
	}

	// cwltool:Secrets stripping: move the value of every workflow input
	// declared secret out of inputs and into the submission's secrets
	// store, replacing it with the shared placeholder. See
	// pkg/model.SecretNameForInput for the key the worker derives back.
	secrets := supplied
	for _, id := range wf.SecretInputs {
		v, ok := inputs[id]
		if !ok {
			continue
		}
		if secrets == nil {
			secrets = map[string]string{}
		}
		secrets[model.SecretNameForInput(id)] = v.(string)
		inputs[id] = model.SecretInputPlaceholder
	}

	names := make([]string, 0, len(secrets))
	for name := range secrets {
		names = append(names, name)
	}
	sort.Strings(names)
	if len(names) == 0 {
		names = nil
	}
	return &ui.PreparedSecrets{Secrets: secrets, Names: names, Retention: retentionPolicy.String()}, nil
}
