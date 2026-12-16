package service

import (
	"context"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
)

// OpenAIHTTPRecoveryEndpoint identifies the actual Forward model pipeline.
// Chat and Messages share a scheduling capability but transform inputs differently.
type OpenAIHTTPRecoveryEndpoint uint8

const (
	OpenAIHTTPRecoveryResponses OpenAIHTTPRecoveryEndpoint = iota
	OpenAIHTTPRecoveryChatCompletions
	OpenAIHTTPRecoveryMessages
	OpenAIHTTPRecoveryAlphaSearch
	OpenAIHTTPRecoveryGenericMessages
)

// OpenAIHTTPRecoveryModel keeps the distinct model inputs at an existing
// eligibility checkpoint. An empty BodyModel means its platform channel mapping
// has not been selected yet; no final account/wire model is cached here.
type OpenAIHTTPRecoveryModel struct {
	ClientRequestedModel string
	ChannelInputModel    string
	BodyModel            string
	Endpoint             OpenAIHTTPRecoveryEndpoint
	MessagesDefaultModel string
}

// WithChannelMapping fills an unprepared body model with the literal value the
// handler will put in JSON. It leaves an already prepared body unchanged.
func (model OpenAIHTTPRecoveryModel) WithChannelMapping(mapping ChannelMappingResult) OpenAIHTTPRecoveryModel {
	if model.BodyModel != "" {
		return model
	}
	model.BodyModel = model.ChannelInputModel
	if mapping.Mapped {
		model.BodyModel = mapping.MappedModel
	}
	return model
}

func (s *OpenAIGatewayService) readOpenAIHTTPRecoveryChannelMapping(ctx context.Context, request OpenAIAccountScheduleRequest) ChannelMappingResult {
	channelCtx := WithResolvedTargetPlatform(ctx, PlatformOpenAI)
	return s.CompositePoolAttemptChannelMapping(channelCtx, request.GroupID, request.HTTPRecoveryModel.ChannelInputModel)
}

func (s *OpenAIGatewayService) readOpenAIHTTPRecoveryChannelRestriction(ctx context.Context, account *Account, request OpenAIAccountScheduleRequest) (platformRestricted, accountRestricted bool) {
	mapping := s.readOpenAIHTTPRecoveryChannelMapping(ctx, request)
	return s.ReadOpenAIHTTPRecoveryChannelRestrictionForMapping(ctx, account, request, mapping)
}

// ReadOpenAIHTTPRecoveryChannelRestrictionForMapping uses the mapping already
// chosen for this attempt, then reads the current price restriction. It preserves
// the distinction between a denied platform and one denied account mapping.
func (s *OpenAIGatewayService) ReadOpenAIHTTPRecoveryChannelRestrictionForMapping(
	ctx context.Context,
	account *Account,
	request OpenAIAccountScheduleRequest,
	mapping ChannelMappingResult,
) (platformRestricted, accountRestricted bool) {
	if request.GroupID == nil || s.channelService == nil {
		return false, false
	}
	model := request.HTTPRecoveryModel.WithChannelMapping(mapping)
	channelCtx := WithResolvedTargetPlatform(ctx, PlatformOpenAI)
	pricingModel := billingModelForRestriction(mapping.BillingModelSource, model.ClientRequestedModel, model.BodyModel)
	if pricingModel != "" {
		return s.channelService.IsModelRestricted(channelCtx, *request.GroupID, pricingModel), false
	}
	if mapping.BillingModelSource != BillingModelSourceUpstream || account == nil {
		return false, false
	}
	upstreamModel := s.resolveOpenAIHTTPRecoveryUpstreamModel(account, model, request.RequireCompact)
	if upstreamModel == "" {
		return false, false
	}
	return false, s.channelService.IsModelRestricted(channelCtx, *request.GroupID, upstreamModel)
}

func (s *OpenAIGatewayService) resolveOpenAIHTTPRecoveryUpstreamModel(account *Account, model OpenAIHTTPRecoveryModel, requireCompact bool) string {
	switch model.Endpoint {
	case OpenAIHTTPRecoveryMessages, OpenAIHTTPRecoveryGenericMessages:
		// Use the actual Messages input rule, including when the group default
		// is empty. The scheduler's broader alias helper is a different contract.
		request := &apicompat.AnthropicRequest{Model: model.BodyModel}
		if model.Endpoint == OpenAIHTTPRecoveryGenericMessages {
			request.Model = normalizeClaudeCodeLongContextModel(request.Model)
		}
		applyOpenAICompatModelNormalization(request)
		billingModel := resolveOpenAIForwardModel(account, request.Model, model.MessagesDefaultModel)
		return normalizeOpenAIModelForUpstream(account, billingModel)
	case OpenAIHTTPRecoveryChatCompletions:
		billingModel := resolveOpenAIForwardModel(account, model.BodyModel, "")
		return normalizeOpenAIModelForUpstream(account, billingModel)
	case OpenAIHTTPRecoveryAlphaSearch:
		return normalizeOpenAIModelForUpstream(account, account.GetMappedModel(strings.TrimSpace(model.BodyModel)))
	default:
		_, upstreamModel := s.resolveOpenAIResponsesInitialMappedModels(account, model.BodyModel, requireCompact)
		if requireCompact {
			return upstreamModel
		}
		return openAIResponsesImageOnlyMainModel(upstreamModel)
	}
}
