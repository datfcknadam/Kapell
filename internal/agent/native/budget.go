package native

import (
	"kapell/internal/domain"
	"kapell/internal/siwc"
)

// Text estimate is a coarse planning heuristic. The admission rule remains the
// R16 serialization guard. Neither number counts provider-internal tokens.
func promptBudget(prompt string, required int) domain.NativePromptBudget {
	upper := estimate(prompt)
	return domain.NativePromptBudget{
		RawBytes: len(prompt), SerializedBytes: siwc.ResponseRequestBytes(domain.GPT6Sol, prompt, "low"),
		EstimatedPrompt: (len(prompt) + 2) / 3, UpperBound: upper,
		InputHeadroom: inputEnvelopeHeadroom, Total: upper, Required: required,
		Method: "approximate UTF-8 bytes / 3; admission uses legacy JSON-string bytes plus headroom",
	}
}
