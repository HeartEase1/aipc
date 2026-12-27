package service

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestAPIKeyAuthSnapshotPreservesFastMode(t *testing.T) {
	svc := &APIKeyService{}
	key := &APIKey{
		ID: 4, UserID: 9, Name: "fast", Status: StatusActive, FastMode: true,
		User: &User{ID: 9, Status: StatusActive, Role: RoleUser},
	}

	snapshot := svc.snapshotFromAPIKey(context.Background(), key)
	require.NotNil(t, snapshot)
	require.Equal(t, apiKeyAuthSnapshotVersion, snapshot.Version)
	require.True(t, snapshot.FastMode)

	restored := svc.snapshotToAPIKey("sk-fast", snapshot)
	require.True(t, restored.FastMode)
	require.Equal(t, "sk-fast", restored.Key)
}

func TestAPIKeyFastModeContextDefaultsOff(t *testing.T) {
	require.False(t, APIKeyFastModeEnabled(context.Background()))
	require.True(t, APIKeyFastModeEnabled(WithAPIKeyFastMode(context.Background(), true)))
}

func TestAPIKeyFastModeUsesFinalUpstreamTierAndRespectsGlobalPolicy(t *testing.T) {
	account := &Account{Platform: PlatformOpenAI, Type: AccountTypeAPIKey}
	ctx := WithAPIKeyFastMode(context.Background(), true)
	body := []byte(`{"model":"gpt-5.6-sol","service_tier":"flex"}`)

	allow := newOpenAIGatewayServiceWithSettings(t, DefaultOpenAIFastPolicySettings())
	forwarded, err := allow.applyOpenAIFastPolicyToBody(ctx, account, "gpt-5.6-sol", body)
	require.NoError(t, err)
	require.Equal(t, OpenAIFastTierPriority, gjson.GetBytes(forwarded, "service_tier").String())

	filter := newOpenAIGatewayServiceWithSettings(t, openAIFastFilterPriorityPolicy())
	forwarded, err = filter.applyOpenAIFastPolicyToBody(ctx, account, "gpt-5.6-sol", body)
	require.NoError(t, err)
	require.False(t, gjson.GetBytes(forwarded, "service_tier").Exists())

	forwarded, err = allow.applyOpenAIFastPolicyToBody(ctx,
		&Account{Platform: PlatformAnthropic, Type: AccountTypeAPIKey}, "claude-sonnet-4-5", body)
	require.NoError(t, err)
	require.Equal(t, string(body), string(forwarded), "the key preference must not affect another platform")
}

func TestAPIKeyFastModeRelayBillingWithGroupLongContextExemption(t *testing.T) {
	const model = "gpt-6.3-astra"
	ctx := WithAPIKeyFastMode(context.Background(), true)
	key := &APIKey{Group: &Group{
		ID: 1, Platform: PlatformOpenAI, LongContextPricingEnabled: true,
		LongContextPricingExemptModels: []string{model},
	}}
	for _, tc := range []struct {
		name      string
		optIn     bool
		policy    *OpenAIFastPolicySettings
		inputPerM float64
	}{
		{"upstream default", false, DefaultOpenAIFastPolicySettings(), 8},
		{"relay keeps outbound Fast", true, DefaultOpenAIFastPolicySettings(), 16},
		{"global filter removes Fast", true, openAIFastFilterPriorityPolicy(), 8},
	} {
		t.Run(tc.name, func(t *testing.T) {
			account := &Account{
				Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
				Credentials: map[string]any{"base_url": "https://relay.example/v1"},
				Extra:       map[string]any{OpenAIIgnoreDefaultServiceTierDowngradeExtraKey: tc.optIn},
			}
			gateway := newOpenAIGatewayServiceWithSettings(t, tc.policy)
			gateway.billingService = NewBillingService(nil, nil)
			gateway.resolver = NewModelPricingResolver(nil, gateway.billingService)
			body, err := gateway.applyOpenAIFastPolicyToBody(ctx, account, model, []byte(`{"model":"gpt-6.3-astra"}`))
			require.NoError(t, err)
			outbound := gjson.GetBytes(body, "service_tier").String()
			tier := ResolveOpenAIServiceTierBilling(account, outbound, "default")
			cost, err := gateway.calculateOpenAIRecordUsageTokenCost(ctx, key, model, 0.5, time.Now(),
				UsageTokens{InputTokens: 272001}, 0, false, tier.Billing, "high", nil, false)
			require.NoError(t, err)
			require.False(t, cost.LongContextBillingApplied)
			require.InDelta(t, 272001*tc.inputPerM/1e6*0.5, cost.ActualCost, 1e-12)
		})
	}
}
