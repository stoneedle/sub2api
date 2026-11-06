package newapi

import (
	"context"
	"errors"
	"strconv"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

// Provider configuration belongs to auth; existing-user credentials remain
// owned by PlanUsers. Inactive providers need no copied secrets or new runtime.
func planSourceExternalAuth(b Bundle, p *AuthPlan, rows []struct{ Key, Value string }) error {
	keys := map[string]string{"GitHubOAuthEnabled": "github", "LinuxDOOAuthEnabled": "linuxdo", "TelegramOAuthEnabled": "telegram", "WeChatAuthEnabled": "wechat", "discord.enabled": "discord", "oidc.enabled": "oidc"}
	active, seen := map[string]bool{}, map[string]bool{}
	for _, row := range rows {
		provider, relevant := keys[row.Key]
		if !relevant {
			continue
		}
		if seen[row.Key] {
			return errors.New("duplicate source external auth option; refusing ambiguous provider policy")
		}
		seen[row.Key] = true
		enabled := row.Value == "true"
		if row.Key == "discord.enabled" || row.Key == "oidc.enabled" {
			var err error
			enabled, err = strconv.ParseBool(row.Value)
			if err != nil {
				return errors.New("invalid registered source OAuth enablement; prior runtime state cannot be inferred from the bundle")
			}
		}
		if enabled {
			active[provider] = true
		}
	}
	p.SourceOAuthProviders = sortedKeys(active)
	p.SourceCustomOAuthProviders = b.rowCount("custom_oauth_providers")
	if len(active) > 0 {
		p.Findings = append(p.Findings, Finding{Code: "SOURCE_OAUTH_PROVIDER_MAPPING_REQUIRED", Detail: "enabled source login providers require their own native configuration/identity disposition; local email settings do not migrate or disable them"})
	}
	if p.SourceCustomOAuthProviders > 0 {
		p.Findings = append(p.Findings, Finding{Code: "SOURCE_CUSTOM_OAUTH_MAPPING_REQUIRED", Detail: "configured custom provider records, including inactive drafts, require explicit native disposition; do not discard or copy secrets into an unrelated provider"})
	}
	return nil
}

func verifyNativeExternalAuthDisabled(ctx context.Context, svc *service.SettingService) error {
	// This existing reader exposes OIDC's effective gate without discovery HTTP.
	// Never call the resolving OIDC getter on an enabled provider merely to
	// establish that it needs disposition.
	public, err := svc.GetPublicSettings(ctx)
	if err != nil {
		return errors.New("native external auth public reader failed; credentials suppressed")
	}
	if public.GitHubOAuthEnabled || public.GoogleOAuthEnabled || public.LinuxDoOAuthEnabled || public.DingTalkOAuthEnabled || public.WeChatOAuthEnabled || public.WeChatOAuthOpenEnabled || public.WeChatOAuthMPEnabled || public.WeChatOAuthMobileEnabled || public.OIDCOAuthEnabled {
		return errors.New("native external login is enabled; resolve its owner before local auth migration; credentials suppressed")
	}
	for _, read := range []func() error{
		func() error { _, e := svc.GetEmailOAuthProviderConfig(ctx, "github"); return e },
		func() error { _, e := svc.GetEmailOAuthProviderConfig(ctx, "google"); return e },
		func() error { _, e := svc.GetLinuxDoConnectOAuthConfig(ctx); return e },
		func() error { _, e := svc.GetDingTalkConnectOAuthConfig(ctx); return e },
		func() error { _, e := svc.GetWeChatConnectOAuthConfig(ctx); return e },
		func() error { _, e := svc.GetOIDCConnectOAuthConfig(ctx); return e },
	} {
		// Invalid credentials, unreadable settings and other errors are not proof
		// of a disabled provider, even if its public button happens to be hidden.
		if infraerrors.Reason(read()) != "OAUTH_DISABLED" {
			return errors.New("native external auth is active, invalid or unreadable rather than explicitly disabled; credentials suppressed")
		}
	}
	return nil
}
