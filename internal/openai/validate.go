package openai

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
)

// validateRequest checks the request fields the gateway accepts but does
// not forward (sampling, audio, logprobs, metadata and friends) against
// the OpenAI reference ranges, so a malformed value fails loudly instead
// of being silently ignored. It returns an error message and the
// offending parameter name, both empty when the request is valid.
func validateRequest(req *ChatRequest) (string, string) {
	if req.Temperature != nil && (*req.Temperature < 0 || *req.Temperature > 2) {
		return "temperature must be between 0 and 2", "temperature"
	}
	if req.TopP != nil && (*req.TopP < 0 || *req.TopP > 1) {
		return "top_p must be between 0 and 1", "top_p"
	}
	if req.PresencePenalty != nil && (*req.PresencePenalty < -2 || *req.PresencePenalty > 2) {
		return "presence_penalty must be between -2 and 2", "presence_penalty"
	}
	if req.FrequencyPenalty != nil && (*req.FrequencyPenalty < -2 || *req.FrequencyPenalty > 2) {
		return "frequency_penalty must be between -2 and 2", "frequency_penalty"
	}
	if len(req.LogitBias) > 0 && string(req.LogitBias) != "null" {
		var bias map[string]float64
		if json.Unmarshal(req.LogitBias, &bias) != nil {
			return "logit_bias must be an object mapping token ids to numbers", "logit_bias"
		}
		for k, v := range bias {
			if _, err := strconv.Atoi(k); err != nil {
				return fmt.Sprintf("logit_bias key %q is not a token id", k), "logit_bias"
			}
			if v < -100 || v > 100 {
				return "logit_bias values must be between -100 and 100", "logit_bias"
			}
		}
	}
	if req.TopLogprobs != nil {
		if !req.Logprobs {
			return "top_logprobs requires logprobs to be true", "top_logprobs"
		}
		if *req.TopLogprobs < 0 || *req.TopLogprobs > 20 {
			return "top_logprobs must be between 0 and 20", "top_logprobs"
		}
	}
	if req.StreamOptions != nil && !req.Stream {
		return "stream_options is only allowed when stream is true", "stream_options"
	}
	switch req.ServiceTier {
	case "", "auto", "default", "flex", "scale", "priority":
	default:
		return fmt.Sprintf("service_tier %q is not a valid value", req.ServiceTier), "service_tier"
	}
	if len(req.Metadata) > 0 && string(req.Metadata) != "null" {
		var meta map[string]string
		if json.Unmarshal(req.Metadata, &meta) != nil {
			return "metadata must be an object mapping strings to strings", "metadata"
		}
		if len(meta) > 16 {
			return "metadata can carry at most 16 key-value pairs", "metadata"
		}
		for k, v := range meta {
			if len(k) > 64 || len(v) > 512 {
				return "metadata keys are at most 64 characters and values at most 512", "metadata"
			}
		}
	}
	if len(req.Prediction) > 0 && string(req.Prediction) != "null" {
		var pred struct {
			Type    string          `json:"type"`
			Content json.RawMessage `json:"content"`
		}
		if json.Unmarshal(req.Prediction, &pred) != nil || pred.Type != "content" || len(pred.Content) == 0 {
			return "prediction must be an object with type \"content\" and a content field", "prediction"
		}
		var predText string
		var predParts []json.RawMessage
		if json.Unmarshal(pred.Content, &predText) != nil && json.Unmarshal(pred.Content, &predParts) != nil {
			return "prediction content must be a string or an array of content parts", "prediction"
		}
	}
	audioWanted := false
	for _, m := range req.Modalities {
		switch m {
		case "text":
		case "audio":
			audioWanted = true
		default:
			return fmt.Sprintf("modality %q is not a valid value", m), "modalities"
		}
	}
	if audioWanted && req.Audio == nil {
		return "audio parameters are required when the audio modality is requested", "audio"
	}
	if req.Audio != nil {
		if !validVoice(req.Audio.Voice) {
			return "audio.voice is required (a voice name or a custom voice object with an id)", "audio"
		}
		switch req.Audio.Format {
		case "wav", "mp3", "flac", "opus", "pcm16":
		default:
			return fmt.Sprintf("audio format %q is not a valid value", req.Audio.Format), "audio"
		}
	}
	switch req.Verbosity {
	case "", "low", "medium", "high":
	default:
		return fmt.Sprintf("verbosity %q is not a valid value", req.Verbosity), "verbosity"
	}
	return "", ""
}

// validVoice accepts a voice name or a custom voice object {"id": "..."}.
func validVoice(raw json.RawMessage) bool {
	var name string
	if json.Unmarshal(raw, &name) == nil {
		return name != ""
	}
	var obj struct {
		ID string `json:"id"`
	}
	return json.Unmarshal(raw, &obj) == nil && obj.ID != ""
}

var toolNameRe = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

// validateTools checks function tool definitions: standard name shape,
// no duplicates, and parameters that are a JSON object when present.
func validateTools(tools []Tool) string {
	seen := map[string]bool{}
	for _, tool := range tools {
		if tool.Type != "function" {
			continue
		}
		name := tool.Function.Name
		if !toolNameRe.MatchString(name) {
			return fmt.Sprintf("function name %q must match ^[a-zA-Z0-9_-]{1,64}$", name)
		}
		if seen[name] {
			return fmt.Sprintf("duplicate function name %q", name)
		}
		seen[name] = true
		if len(tool.Function.Parameters) > 0 && string(tool.Function.Parameters) != "null" {
			var obj map[string]json.RawMessage
			if json.Unmarshal(tool.Function.Parameters, &obj) != nil {
				return fmt.Sprintf("parameters of function %q must be a JSON object", name)
			}
		}
	}
	return ""
}
