package streamexec

import (
	"encoding/json"
	"slices"
	"strings"
)

func DeferredMQTTEligible(request ProgramRequest) bool {
	if len(request.DeferredMQTTSources) == 0 || ValidateDeferredMQTTPublishes(request, ProgramResult{}) != nil {
		return false
	}
	aliases := make(map[string]bool, len(request.DeferredMQTTSources))
	for alias := range request.DeferredMQTTSources {
		aliases[alias] = true
	}
	return StatelessDeferredMQTTProgram(request.Code, aliases)
}

func ValidateDeferredMQTTPublishes(request ProgramRequest, result ProgramResult) error {
	if len(request.DeferredMQTTSources) == 0 {
		if len(result.DeferredPublishes) != 0 || result.DeferredDropped != 0 {
			return ErrOutput
		}
		return nil
	}
	if request.CheckOnly || request.AllowHTTPReply || request.CaptureLogs || request.ExpectedManifest == nil || len(request.DeferredMQTTSources) != 1 ||
		result.DeferredDropped < 0 || result.DeferredDropped > 1 || len(result.DeferredPublishes)+result.DeferredDropped > 1 {
		return ErrOutput
	}
	allowed := make(map[string]ProgramSource, len(request.DeferredMQTTSources))
	for alias, source := range request.DeferredMQTTSources {
		bound, ok := request.SourceAliases[alias]
		if !ok || !ValidSourceAlias(alias) || source.ID != bound.ID || source.Alias != bound.Alias ||
			!slices.Equal(source.Resources, bound.Resources) || source.Key() == "" {
			return ErrOutput
		}
		for otherAlias, other := range request.SourceAliases {
			if otherAlias != alias && other.Key() == source.Key() {
				return ErrOutput
			}
		}
		found := false
		for _, declared := range request.ExpectedManifest.Sources {
			if declared.ID == source.ID && declared.Alias == source.Alias && slices.Equal(declared.Resources, source.Resources) {
				found = true
				break
			}
		}
		if !found {
			return ErrOutput
		}
		allowed[source.Key()] = source
	}
	for _, call := range result.DeferredPublishes {
		source, ok := allowed[call.SourceKey()]
		topic, hasPrefix := strings.CutPrefix(call.ResourceRef, "mqtt:")
		if !ok || call.Kind != "source.publish" || !hasPrefix || topic == "" || strings.ContainsAny(topic, "+#\x00") ||
			len(call.Options) != 0 || !slices.Contains(source.Resources, call.ResourceRef) ||
			len(call.Input) == 0 || !json.Valid(call.Input) || !AllowsProgramCall(*request.ExpectedManifest, call) {
			return ErrOutput
		}
	}
	return nil
}
