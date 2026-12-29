package workbuddy

import (
	"context"
	"errors"
	"maps"
	"strings"
	"sync"
	"time"
)

const (
	refreshLead           = 5 * time.Minute
	refreshResultLifetime = time.Minute
	refreshRequestTimeout = 30 * time.Second
	refreshIntervalMin    = 5 * time.Minute
)

type refreshRequest struct {
	AuthID         string
	AuthProvider   string
	StorageJSON    []byte
	Metadata       map[string]any
	HostCallbackID string `json:"host_callback_id"`
}

// RefreshResponse follows CPA's existing auth.refresh response contract.
type RefreshResponse struct {
	Auth             AuthData
	NextRefreshAfter time.Time
}

type rotationKey struct {
	refresh    string
	generation string
}
type tokenRotation struct {
	sourceAccess string
	next         credential
	at           time.Time
	persist      bool
	saved        bool
}

type refreshAccount struct {
	gate chan struct{}
	// mu protects results and every field of its entries. It is only held for
	// short map operations, never across network or host callbacks, so waiting
	// for it cannot be blocked behind an in-flight refresh.
	mu      sync.Mutex
	results map[rotationKey]*tokenRotation
}

func (a *refreshAccount) lookupRotation(key rotationKey, stored credential) (tokenRotation, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for cachedKey, result := range a.results {
		if result.persist && !result.saved {
			if cachedKey.generation != key.generation {
				delete(a.results, cachedKey)
			}
			continue
		}
		if time.Since(result.at) >= refreshResultLifetime {
			delete(a.results, cachedKey)
		}
	}
	cached := a.results[key]
	if cached == nil {
		return tokenRotation{}, false
	}
	if cached.sourceAccess == stored.AccessToken ||
		(cached.next.AccessToken == stored.AccessToken && cached.next.RefreshToken == stored.RefreshToken) {
		return *cached, true
	}
	return tokenRotation{}, false
}

func (a *refreshAccount) storeRotation(key rotationKey, rotation tokenRotation) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if existing := a.results[key]; existing != nil &&
		existing.next.AccessToken == rotation.next.AccessToken &&
		existing.next.RefreshToken == rotation.next.RefreshToken {
		rotation.saved = existing.saved
	}
	a.results[key] = &rotation
}

func (a *refreshAccount) markSaved(stored credential) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, result := range a.results {
		if result.next.AccessToken == stored.AccessToken && result.next.RefreshToken == stored.RefreshToken {
			result.saved = true
		}
	}
}

func checkedAuth(id, authProvider string, raw []byte, metadata map[string]any) (AuthData, error) {
	stored, fields, handled, err := credentialFromJSON(raw)
	if err != nil {
		return AuthData{}, err
	}
	if authProvider != provider || !handled {
		return AuthData{}, failure("invalid_credentials", "refresh requires WorkBuddy browser credentials", 400)
	}
	maps.Copy(fields, metadata)
	auth, err := authFromCredential(stored, fields)
	if err != nil {
		return AuthData{}, err
	}
	if id != auth.ID {
		return AuthData{}, failure("identity_mismatch", "credential scope does not match the selected account", 400)
	}
	return auth, nil
}

func mergeCredentialTokens(base, next credential) credential {
	base.AccessToken = next.AccessToken
	base.RefreshToken = next.RefreshToken
	base.Domain = next.Domain
	base.TokenType = next.TokenType
	base.ExpiresAt = next.ExpiresAt
	base.RefreshExpiresAt = next.RefreshExpiresAt
	base.Generation = next.Generation
	if base.ModelSnapshot == nil || next.ModelSnapshot != nil && !base.ModelSnapshot.CapturedAt.After(next.ModelSnapshot.CapturedAt) {
		base.ModelSnapshot = next.ModelSnapshot
		base.ModelDiscoveryFailure = next.ModelDiscoveryFailure
	}
	return base
}

func rotatedAuth(base AuthData, next credential) (AuthData, error) {
	stored, metadata, _, err := credentialFromJSON(base.StorageJSON)
	if err != nil {
		return AuthData{}, err
	}
	maps.Copy(metadata, base.Metadata)
	return authFromCredential(mergeCredentialTokens(stored, next), metadata)
}

func refreshFailure(err error) error {
	if detail, ok := errors.AsType[*upstreamError](err); ok {
		if detail.authReason == "invalid_grant" || detail.authReason == "revoked" {
			return failure("invalid_grant", "WorkBuddy refused the refresh grant; sign in again", 401)
		}
		if detail.status == 401 || detail.code == 11001 || detail.code == 12153 {
			return failure("refresh_rejected", "WorkBuddy refused the refresh token; sign in again", 401)
		}
		if detail.status == 408 {
			return failure("refresh_timeout", "WorkBuddy token refresh timed out", 504)
		}
		if detail.status == 429 {
			return failure("refresh_rate_limited", "WorkBuddy token refresh was rate limited", 429)
		}
		if detail.status >= 400 && detail.status < 500 {
			return failure("refresh_failed", "WorkBuddy token refresh was refused", detail.status)
		}
		return failure("refresh_failed", "WorkBuddy token refresh failed", 502)
	}
	if detail, ok := errors.AsType[*Error](err); ok {
		if detail.Code == "login_cancelled" {
			return failure("request_cancelled", "WorkBuddy token refresh was cancelled or expired", 408)
		}
		return detail
	}
	return failure("refresh_failed", "WorkBuddy token refresh failed", 502)
}

func canAttemptRenew(stored credential) bool {
	if strings.TrimSpace(stored.RefreshToken) == "" {
		return false
	}
	return stored.RefreshExpiresAt == nil || time.Now().Before(*stored.RefreshExpiresAt)
}

// renew shares a short-lived upstream result only within the supplied account
// and login generation. The host Manager owns installation and persistence.
func (s *Service) renew(ctx context.Context, auth AuthData, callbackID string, call func(string, []byte) ([]byte, error)) (AuthData, error) {
	nextAuth, _, _, err := s.renewAccount(ctx, auth, callbackID, call, false, false)
	return nextAuth, err
}

func (s *Service) renewForSave(ctx context.Context, auth AuthData, callbackID string, call func(string, []byte) ([]byte, error)) (AuthData, error) {
	nextAuth, _, _, err := s.renewAccount(ctx, auth, callbackID, call, false, true)
	return nextAuth, err
}

func (s *Service) renewWithDiscovery(ctx context.Context, auth AuthData, callbackID string, call func(string, []byte) ([]byte, error)) (ModelResponse, error) {
	nextAuth, resp, discovered, err := s.renewAccount(ctx, auth, callbackID, call, true, false)
	if err != nil {
		if nextAuth.ID == "" {
			return resp, err
		}
		// The token was already rotated upstream. Discovery success is not a
		// credential condition: return the renewed AuthUpdate and keep the last
		// good models instead of failing the RPC and discarding the token.
		resp.Provider = provider
		if len(resp.Models) == 0 {
			resp.Models = s.snapshotModelInfos(nextAuth)
		}
		resp.AuthUpdate = nextAuth
		return resp, nil
	}
	if !discovered {
		resp, err = s.discoverModelsWithoutRenew(ctx, authModelRequest{
			AuthID:         nextAuth.ID,
			AuthProvider:   nextAuth.Provider,
			StorageJSON:    nextAuth.StorageJSON,
			Metadata:       nextAuth.Metadata,
			HostCallbackID: callbackID,
		}, call)
		if err != nil {
			if nextAuth.ID == "" {
				return ModelResponse{}, err
			}
			// A cached rotation is still a renewed token: keep the AuthUpdate and
			// the last good models even if discovery was cancelled.
			resp.Provider = provider
			if len(resp.Models) == 0 {
				resp.Models = s.snapshotModelInfos(nextAuth)
			}
			resp.AuthUpdate = nextAuth
			return resp, nil
		}
		if resp.AuthUpdate.ID != "" {
			nextAuth = resp.AuthUpdate
		}
	}
	if resp.AuthUpdate.ID == "" {
		resp.AuthUpdate = nextAuth
	}
	return resp, nil
}

func (s *Service) renewAccount(ctx context.Context, auth AuthData, callbackID string, call func(string, []byte) ([]byte, error), captureDiscovery, persist bool) (AuthData, ModelResponse, bool, error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return AuthData{}, ModelResponse{}, false, failure("service_closed", "WorkBuddy service is closed", 503)
	}
	if s.refreshes == nil {
		s.refreshes = make(map[string]*refreshAccount)
	}
	account := s.refreshes[auth.ID]
	if account == nil {
		account = &refreshAccount{gate: make(chan struct{}, 1), results: make(map[rotationKey]*tokenRotation)}
		s.refreshes[auth.ID] = account
	}
	s.mu.Unlock()
	select {
	case account.gate <- struct{}{}:
		defer func() { <-account.gate }()
	case <-ctx.Done():
		return AuthData{}, ModelResponse{}, false, failure("request_cancelled", "WorkBuddy token refresh was cancelled or expired", 408)
	}
	if ctx.Err() != nil {
		return AuthData{}, ModelResponse{}, false, failure("request_cancelled", "WorkBuddy token refresh was cancelled or expired", 408)
	}
	stored, _, _, err := credentialFromJSON(auth.StorageJSON)
	if err != nil {
		return AuthData{}, ModelResponse{}, false, err
	}
	key := rotationKey{stored.RefreshToken, stored.Generation}
	if cached, ok := account.lookupRotation(key, stored); ok {
		nextAuth, err := rotatedAuth(auth, cached.next)
		return nextAuth, ModelResponse{}, false, err
	}
	if stored.RefreshToken == "" {
		return AuthData{}, ModelResponse{}, false, failure("refresh_unavailable", "WorkBuddy credentials have no refresh token; sign in again", 401)
	}
	if stored.RefreshExpiresAt != nil && !time.Now().Before(*stored.RefreshExpiresAt) {
		return AuthData{}, ModelResponse{}, false, failure("refresh_expired", "WorkBuddy refresh token has expired; sign in again", 401)
	}
	chosen, err := credentialSite(stored)
	if err != nil {
		return AuthData{}, ModelResponse{}, false, err
	}
	headers, err := auth.RequestHeaders()
	if err != nil {
		return AuthData{}, ModelResponse{}, false, err
	}
	delete(headers, "Authorization")
	headers["X-Refresh-Token"] = []string{stored.RefreshToken}
	headers["X-Auth-Refresh-Source"] = []string{"plugin"}
	var token tokenData
	refreshCtx, cancelRefresh := context.WithTimeout(context.WithoutCancel(ctx), refreshRequestTimeout)
	defer cancelRefresh()
	if err := s.requestWithProxy(refreshCtx, chosen, callbackID, call, auth.ProxyURL, "POST", "/v2/plugin/auth/token/refresh", headers, []byte("{}"), &token); err != nil {
		return AuthData{}, ModelResponse{}, false, refreshFailure(err)
	}
	if !token.valid() {
		return AuthData{}, ModelResponse{}, false, failure("invalid_refresh_response", "WorkBuddy returned invalid renewed credentials", 502)
	}
	token.resolveExpiry(time.Now())
	next := stored
	next.AccessToken = token.AccessToken
	if token.RefreshToken != "" {
		next.RefreshToken = token.RefreshToken
	}
	if token.Domain != "" {
		next.Domain = token.Domain
	}
	if token.TokenType != "" {
		next.TokenType = token.TokenType
	}
	next.ExpiresAt = time.UnixMilli(token.ExpiresAt).UTC()
	if token.RefreshExpiresAt > 0 {
		expiry := time.UnixMilli(token.RefreshExpiresAt).UTC()
		next.RefreshExpiresAt = &expiry
	} else if token.RefreshToken != "" && token.RefreshToken != stored.RefreshToken {
		next.RefreshExpiresAt = nil
	}
	nextAuth, err := rotatedAuth(auth, next)
	if err != nil {
		return AuthData{}, ModelResponse{}, false, err
	}
	account.storeRotation(key, tokenRotation{sourceAccess: stored.AccessToken, next: next, at: time.Now(), persist: persist})
	var resp ModelResponse
	var discErr error
	if captureDiscovery {
		resp, discErr = s.discoverModelsWithoutRenew(ctx, authModelRequest{
			AuthID:         nextAuth.ID,
			AuthProvider:   nextAuth.Provider,
			StorageJSON:    nextAuth.StorageJSON,
			Metadata:       nextAuth.Metadata,
			HostCallbackID: callbackID,
		}, call)
		if resp.AuthUpdate.ID != "" {
			nextAuth = resp.AuthUpdate
		}
	} else {
		nextAuth = s.captureModelSnapshot(ctx, nextAuth, callbackID, call)
	}
	next, _, _, err = credentialFromJSON(nextAuth.StorageJSON)
	if err != nil {
		return nextAuth, resp, captureDiscovery, nil
	}
	account.storeRotation(key, tokenRotation{sourceAccess: stored.AccessToken, next: next, at: time.Now(), persist: persist})
	if captureDiscovery && discErr != nil {
		return nextAuth, resp, true, discErr
	}
	return nextAuth, resp, captureDiscovery, nil
}

func (s *Service) refresh(ctx context.Context, raw []byte, call func(string, []byte) ([]byte, error)) (RefreshResponse, error) {
	var req refreshRequest
	if err := decode(raw, &req); err != nil {
		return RefreshResponse{}, err
	}
	auth, err := checkedAuth(req.AuthID, req.AuthProvider, req.StorageJSON, req.Metadata)
	if err != nil {
		return RefreshResponse{}, err
	}
	next, err := s.renew(ctx, auth, req.HostCallbackID, call)
	if err != nil {
		return RefreshResponse{}, err
	}
	return RefreshResponse{Auth: next, NextRefreshAfter: next.NextRefreshAfter}, nil
}

func (s *Service) markRotationSaved(authID string, stored credential) {
	s.mu.Lock()
	account := s.refreshes[authID]
	s.mu.Unlock()
	if account != nil {
		account.markSaved(stored)
	}
}
