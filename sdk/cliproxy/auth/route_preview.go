package auth

import (
	"context"
	"errors"
	"net/url"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// RouteCandidate describes an eligible first attempt, using the dispatcher's opaque
// credential index from the response trace.
type RouteCandidate struct {
	Provider       string `json:"provider"`
	AuthIndex      string `json:"auth_index"`
	UpstreamModel  string `json:"upstream_model"`
	UpstreamOrigin string `json:"upstream_origin,omitempty"`
}

// PreviewRoutes inspects a fresh chat request with no session or credential pin.
// It never calls a selector, a credential refresher or an executor.
func (m *Manager) PreviewRoutes(ctx context.Context, providers []string, model string) ([]RouteCandidate, string, error) {
	if m == nil {
		return nil, "", errors.New("routing manager unavailable")
	}
	if m.HomeEnabled() {
		return nil, "Home selects the route when the request arrives.", nil
	}
	if m.hasPluginScheduler() {
		return nil, "A scheduler plugin selects the account when the request arrives.", nil
	}

	m.mu.RLock()
	if _, affinity := m.selector.(*SessionAffinitySelector); !affinity && !isBuiltInSelector(m.selector) {
		m.mu.RUnlock()
		return nil, "A custom selector chooses the account when the request arrives.", nil
	}
	available, err := m.availableMixedRouteAuthsLocked(ctx, providers, model, cliproxyexecutor.Options{}, "", true)
	m.mu.RUnlock()
	if err != nil {
		// Selection errors can carry the last upstream response. Keep it out of diagnostics.
		return nil, "", errors.New("no eligible account for this model; check credential status and cooldowns")
	}
	// Dispatch skips accounts whose entire upstream alias pool is blocked before
	// making an attempt. Apply priority to the accounts that can actually send.
	modelsByAccount := make(map[*Auth][]string, len(available))
	routable := available[:0]
	for _, account := range available {
		candidates, pooled, _, _ := m.resolveModelCandidatesWithAlias(account, model, false)
		models := m.filterExecutionModelsForRequest(m.withAntigravityModelState(ctx, account), account, model, candidates, pooled)
		if len(models) > 0 {
			modelsByAccount[account] = models
			routable = append(routable, account)
		}
	}
	var routes []RouteCandidate
	for _, account := range highestPriorityAuths(routable) {
		for _, upstream := range modelsByAccount[account] {
			route := RouteCandidate{
				Provider:      canonicalSchedulingProvider(executorKeyFromAuth(account)),
				AuthIndex:     account.EnsureIndex(),
				UpstreamModel: upstream,
			}
			if base, errParse := url.Parse(account.Attributes["base_url"]); errParse == nil && (base.Scheme == "http" || base.Scheme == "https") && base.Host != "" {
				// Paths, queries and userinfo may contain credentials.
				route.UpstreamOrigin = base.Scheme + "://" + base.Host
			}
			routes = append(routes, route)
		}
	}
	if len(routes) == 0 {
		return nil, "", errors.New("no eligible upstream model; check model aliases and cooldowns")
	}
	if len(routes) > 1 {
		return routes, "The dispatcher selects among these eligible routes using the request and current routing state.", nil
	}
	return routes, "", nil
}
