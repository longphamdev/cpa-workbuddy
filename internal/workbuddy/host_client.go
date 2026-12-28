package workbuddy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"
)

const billingRefreshLead = 5 * time.Minute

var errHostSaveIdentityMismatch = failure("host_save_identity_mismatch", "host credential belongs to a different WorkBuddy account; nothing was saved", 409)

func isHostSaveIdentityMismatch(err error) bool {
	detail, ok := errors.AsType[*Error](err)
	return ok && detail.Code == "host_save_identity_mismatch"
}

func sameCredentialAccount(a, b credential) bool {
	return a.Site == b.Site && a.UID == b.UID && a.EnterpriseID == b.EnterpriseID
}

type hostAuthEntry struct {
	ID            string `json:"id,omitempty"`
	AuthIndex     string `json:"auth_index,omitempty"`
	Name          string `json:"name"`
	Type          string `json:"type,omitempty"`
	Provider      string `json:"provider,omitempty"`
	Label         string `json:"label,omitempty"`
	Status        string `json:"status,omitempty"`
	StatusMessage string `json:"status_message,omitempty"`
	Disabled      bool   `json:"disabled,omitempty"`
	Unavailable   bool   `json:"unavailable,omitempty"`
}

type hostAuthRecord struct {
	AuthIndex string
	FileName  string
	Path      string
	RawJSON   []byte
	Auth      AuthData
	Stored    credential
	Site      site
}

func (s *Service) bindHostCall(call func(string, []byte) ([]byte, error)) func(string, []byte) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if call != nil {
		s.hostCall = call
		return call
	}
	return s.hostCall
}

func (s *Service) currentHostCall() func(string, []byte) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hostCall
}

func hostAuthList(call func(string, []byte) ([]byte, error)) ([]hostAuthEntry, error) {
	if call == nil {
		return nil, failure("host_unavailable", "host auth callback is unavailable", 503)
	}
	reply, err := call("host.auth.list", []byte("{}"))
	if err != nil {
		return nil, failure("host_auth_unavailable", "cannot list credentials from the CPA host", 503)
	}
	var envelope struct {
		OK     bool `json:"ok"`
		Result struct {
			Files []hostAuthEntry `json:"files"`
		} `json:"result"`
		Error *struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(reply, &envelope); err != nil || !envelope.OK {
		msg := "cannot list credentials from the CPA host"
		if envelope.Error != nil && strings.TrimSpace(envelope.Error.Message) != "" {
			msg = envelope.Error.Message
		}
		return nil, failure("host_auth_unavailable", msg, 503)
	}
	out := make([]hostAuthEntry, 0, len(envelope.Result.Files))
	for _, entry := range envelope.Result.Files {
		if entry.Provider == provider || entry.Type == provider {
			out = append(out, entry)
		}
	}
	return out, nil
}

// hostAuthStillEnabled checks live host metadata without loading every account.
// A host without the runtime lookup can still supply the existing list RPC.
func hostAuthStillEnabled(call func(string, []byte) ([]byte, error), entry hostAuthEntry) (bool, error) {
	matches := func(current hostAuthEntry) bool {
		return !current.Disabled && current.AuthIndex == entry.AuthIndex && current.ID == entry.ID &&
			(current.Provider == provider || current.Type == provider)
	}
	if call != nil {
		raw, err := json.Marshal(struct {
			AuthIndex string `json:"auth_index"`
		}{AuthIndex: entry.AuthIndex})
		if err != nil {
			return false, failure("internal_error", "cannot encode host auth lookup", 500)
		}
		if reply, err := call("host.auth.get_runtime", raw); err == nil {
			var envelope struct {
				OK     bool `json:"ok"`
				Result struct {
					Auth hostAuthEntry `json:"auth"`
				} `json:"result"`
			}
			if json.Unmarshal(reply, &envelope) == nil && envelope.OK && envelope.Result.Auth.AuthIndex != "" {
				return matches(envelope.Result.Auth), nil
			}
		}
	}
	entries, err := hostAuthList(call)
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(entries, matches), nil
}

func hostAuthGet(call func(string, []byte) ([]byte, error), authIndex string) (hostAuthRecord, error) {
	if call == nil {
		return hostAuthRecord{}, failure("host_unavailable", "host auth callback is unavailable", 503)
	}
	reqRaw, err := json.Marshal(struct {
		AuthIndex string `json:"auth_index"`
	}{AuthIndex: authIndex})
	if err != nil {
		return hostAuthRecord{}, failure("internal_error", "cannot encode host auth lookup", 500)
	}
	reply, err := call("host.auth.get", reqRaw)
	if err != nil {
		return hostAuthRecord{}, failure("host_auth_unavailable", "cannot load credential from the CPA host", 503)
	}
	var envelope struct {
		OK     bool `json:"ok"`
		Result struct {
			AuthIndex string          `json:"auth_index"`
			Name      string          `json:"name"`
			Path      string          `json:"path"`
			JSON      json.RawMessage `json:"json"`
		} `json:"result"`
		Error *struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(reply, &envelope); err != nil || !envelope.OK {
		msg := "cannot load credential from the CPA host"
		if envelope.Error != nil && strings.TrimSpace(envelope.Error.Message) != "" {
			msg = envelope.Error.Message
		}
		return hostAuthRecord{}, failure("auth_not_found", msg, 404)
	}
	return parseHostAuthRecord(envelope.Result.AuthIndex, envelope.Result.Name, envelope.Result.Path, envelope.Result.JSON)
}

func parseHostAuthRecord(authIndex, name, path string, rawJSON []byte) (hostAuthRecord, error) {
	stored, metadata, handled, err := credentialFromJSON(rawJSON)
	if err != nil {
		return hostAuthRecord{}, err
	}
	if !handled {
		return hostAuthRecord{}, failure("invalid_credentials", "credential is not a supported WorkBuddy browser auth", 400)
	}
	chosen, err := credentialSite(stored)
	if err != nil {
		return hostAuthRecord{}, err
	}
	authData, err := authFromCredential(stored, metadata)
	if err != nil {
		return hostAuthRecord{}, err
	}
	fileName := strings.TrimSpace(name)
	if fileName == "" && strings.TrimSpace(path) != "" {
		fileName = filepath.Base(path)
	}
	if fileName == "" {
		fileName = stored.FileName
	}
	if !strings.HasSuffix(strings.ToLower(fileName), ".json") && fileName != "" {
		fileName += ".json"
	}
	return hostAuthRecord{
		AuthIndex: authIndex,
		FileName:  fileName,
		Path:      path,
		RawJSON:   bytes.Clone(rawJSON),
		Auth:      authData,
		Stored:    stored,
		Site:      chosen,
	}, nil
}

func validHostSaveName(name string) bool {
	name = strings.TrimSpace(name)
	return name != "" && filepath.Base(name) == name && !strings.ContainsAny(name, `/\`) && filepath.IsLocal(name)
}

func hostAuthSaveNewCredential(call func(string, []byte) ([]byte, error), auth AuthData) error {
	if call == nil {
		return failure("host_unavailable", "host auth callback is unavailable", 503)
	}
	name := strings.TrimSpace(auth.FileName)
	if name == "" {
		return failure("host_save_failed", "credential is missing the host file name", 502)
	}
	if !validHostSaveName(name) {
		return failure("host_save_failed", "credential file name must not contain a directory", 400)
	}
	saveReq, err := json.Marshal(struct {
		Name string          `json:"name"`
		JSON json.RawMessage `json:"json"`
	}{Name: name, JSON: auth.StorageJSON})
	if err != nil {
		return err
	}
	reply, err := call("host.auth.save", saveReq)
	if err != nil {
		return err
	}
	var envelope struct {
		OK    bool `json:"ok"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(reply, &envelope); err != nil || !envelope.OK {
		msg := "host failed to save imported credential"
		if envelope.Error != nil && strings.TrimSpace(envelope.Error.Message) != "" {
			msg = envelope.Error.Message
		}
		return failure("host_save_failed", msg, 502)
	}
	return nil
}

func hostAuthSaveCredential(call func(string, []byte) ([]byte, error), rec hostAuthRecord, nextAuth AuthData) (bool, error) {
	if call == nil {
		return false, failure("host_unavailable", "host auth callback is unavailable", 503)
	}
	target, _, handled, err := credentialFromJSON(nextAuth.StorageJSON)
	if err != nil {
		return false, err
	}
	if !handled {
		return false, failure("invalid_credentials", "unsupported WorkBuddy browser credentials", 400)
	}
	name := strings.TrimSpace(rec.FileName)
	freshRaw := rec.RawJSON
	if rec.AuthIndex != "" {
		fresh, err := hostAuthGet(call, rec.AuthIndex)
		if err != nil {
			return false, err
		}
		if !sameCredentialAccount(fresh.Stored, target) {
			return false, errHostSaveIdentityMismatch
		}
		if strings.TrimSpace(fresh.FileName) != "" {
			name = strings.TrimSpace(fresh.FileName)
		}
		if len(bytes.TrimSpace(fresh.RawJSON)) > 0 {
			freshRaw = fresh.RawJSON
		}
	} else if name != "" {
		entries, listErr := hostAuthList(call)
		if listErr != nil {
			return false, listErr
		}
		for _, entry := range entries {
			if strings.TrimSpace(entry.Name) != name || strings.TrimSpace(entry.AuthIndex) == "" {
				continue
			}
			fresh, getErr := hostAuthGet(call, entry.AuthIndex)
			if getErr != nil {
				return false, getErr
			}
			if !sameCredentialAccount(fresh.Stored, target) {
				return false, errHostSaveIdentityMismatch
			}
			if len(bytes.TrimSpace(fresh.RawJSON)) > 0 {
				freshRaw = fresh.RawJSON
			}
			break
		}
	}
	if name == "" {
		return false, failure("host_save_failed", "credential is missing the host file name", 502)
	}
	if !validHostSaveName(name) {
		return false, failure("host_save_failed", "credential file name must not contain a directory", 400)
	}
	baseMap := make(map[string]any)
	if len(bytes.TrimSpace(freshRaw)) > 0 {
		if err := json.Unmarshal(freshRaw, &baseMap); err != nil {
			return false, err
		}
	}
	var oldMap map[string]any
	if len(bytes.TrimSpace(rec.RawJSON)) > 0 {
		if err := json.Unmarshal(rec.RawJSON, &oldMap); err != nil {
			return false, err
		}
	}
	var updatedMap map[string]any
	if err := json.Unmarshal(nextAuth.StorageJSON, &updatedMap); err != nil {
		return false, err
	}
	// Only write fields that differ from the record this operation started
	// from. Re-read above so unrelated host/user changes survive.
	tokenConflict := false
	for _, key := range []string{"access_token", "refresh_token"} {
		if oldMap != nil && !reflect.DeepEqual(oldMap[key], baseMap[key]) {
			tokenConflict = true
		}
	}
	for key, value := range updatedMap {
		if oldMap != nil && reflect.DeepEqual(oldMap[key], value) {
			continue
		}
		if tokenConflict && isCredentialTokenField(key) {
			continue
		}
		baseMap[key] = value
	}
	tokensStored := true
	for key, value := range updatedMap {
		if isCredentialTokenField(key) && !reflect.DeepEqual(baseMap[key], value) {
			tokensStored = false
			break
		}
	}
	mergedRaw, err := json.Marshal(baseMap)
	if err != nil {
		return false, err
	}
	saveReq, err := json.Marshal(struct {
		Name string          `json:"name"`
		JSON json.RawMessage `json:"json"`
	}{
		Name: name,
		JSON: mergedRaw,
	})
	if err != nil {
		return false, err
	}
	reply, err := call("host.auth.save", saveReq)
	if err != nil {
		return false, err
	}
	var envelope struct {
		OK    bool `json:"ok"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(reply, &envelope); err != nil || !envelope.OK {
		msg := "host failed to save refreshed credential"
		if envelope.Error != nil && strings.TrimSpace(envelope.Error.Message) != "" {
			msg = envelope.Error.Message
		}
		return false, failure("host_save_failed", msg, 502)
	}
	return tokensStored, nil
}

func isCredentialTokenField(key string) bool {
	switch key {
	case "access_token", "refresh_token", "domain", "token_type", "expires_at", "refresh_expires_at", "credential_generation":
		return true
	}
	return false
}

func (s *Service) resolveAuthRecord(ctx context.Context, callbackID string, call func(string, []byte) ([]byte, error), authIndex string, inlineStorage []byte) (hostAuthRecord, error) {
	if strings.TrimSpace(authIndex) != "" {
		rec, hostErr := hostAuthGet(call, authIndex)
		if hostErr == nil {
			return s.ensureFreshCredential(ctx, callbackID, call, rec)
		}
		if len(bytes.TrimSpace(inlineStorage)) > 0 {
			rec, err := parseHostAuthRecord(authIndex, "", "", inlineStorage)
			if err == nil {
				// The caller supplied credential data but the host lookup failed.
				// We do not know which host file owns auth_index, so use the data
				// for this operation while disabling all write-back.
				rec.FileName = ""
				rec.Path = ""
				rec.Stored.FileName = ""
				rec.Auth.FileName = ""
				return s.ensureFreshCredential(ctx, callbackID, call, rec)
			}
		}
		return hostAuthRecord{}, hostErr
	}
	if len(bytes.TrimSpace(inlineStorage)) > 0 {
		rec, err := parseHostAuthRecord("", "", "", inlineStorage)
		if err != nil {
			return hostAuthRecord{}, err
		}
		return s.ensureFreshCredential(ctx, callbackID, call, rec)
	}
	return hostAuthRecord{}, failure("not_found", "credential is missing auth_index and storage_json", 400)
}

func (s *Service) ensureFreshCredential(ctx context.Context, callbackID string, call func(string, []byte) ([]byte, error), rec hostAuthRecord) (hostAuthRecord, error) {
	if rec.Stored.ExpiresAt.IsZero() || time.Now().Add(billingRefreshLead).Before(rec.Stored.ExpiresAt) {
		return rec, nil
	}
	if strings.TrimSpace(rec.Stored.RefreshToken) == "" {
		return rec, nil
	}
	refreshed, err := s.refreshAndSaveRecord(ctx, callbackID, call, rec)
	if err != nil {
		// If access token is still valid (within the 5m lead), allow the call to
		// attempt upstream before declaring failure.
		if time.Now().Before(rec.Stored.ExpiresAt) {
			return rec, nil
		}
		return hostAuthRecord{}, err
	}
	return refreshed, nil
}

func (s *Service) refreshAndSaveRecord(ctx context.Context, callbackID string, call func(string, []byte) ([]byte, error), rec hostAuthRecord) (hostAuthRecord, error) {
	nextAuth, err := s.renewForSave(ctx, rec.Auth, callbackID, call)
	if err != nil {
		return hostAuthRecord{}, err
	}
	nextStored, _, _, err := credentialFromJSON(nextAuth.StorageJSON)
	if err != nil {
		return hostAuthRecord{}, err
	}
	s.saveRefreshedCredential(call, callbackID, rec, nextAuth, nextStored)
	rec.Auth = nextAuth
	rec.Stored = nextStored
	return rec, nil
}

type pendingCredentialSave struct {
	key      string
	rec      hostAuthRecord
	nextAuth AuthData
	next     credential
	call     func(string, []byte) ([]byte, error)
}

func (s *Service) saveRefreshedCredential(call func(string, []byte) ([]byte, error), callbackID string, rec hostAuthRecord, nextAuth AuthData, nextStored credential) {
	key := strings.TrimSpace(rec.Auth.ID)
	if key == "" {
		key = strings.TrimSpace(rec.AuthIndex)
	}
	finishSaved := func(tokensStored bool) {
		if tokensStored && strings.TrimSpace(rec.FileName) != "" {
			s.markRotationSaved(rec.Auth.ID, nextStored)
		}
		s.clearPendingCredentialSave(key, nextStored)
	}
	tokensStored, err := hostAuthSaveCredential(call, rec, nextAuth)
	if err == nil {
		finishSaved(tokensStored)
		return
	}
	if isHostSaveIdentityMismatch(err) {
		s.clearPendingCredentialSave(key, nextStored)
		emitHostLog(call, callbackID, "warn", "WorkBuddy failed to persist refreshed credential", map[string]any{
			"auth_index": rec.AuthIndex,
			"auth_id":    rec.Auth.ID,
			"error":      err.Error(),
		})
		return
	}
	if key != "" && validHostSaveName(rec.FileName) {
		s.rememberPendingCredentialSave(key, rec, nextAuth, nextStored, call)
	}
	// Retry once immediately so a one-shot host save failure does not wait
	// for another request or for shutdown to recover.
	tokensStored, retryErr := hostAuthSaveCredential(call, rec, nextAuth)
	if retryErr == nil {
		finishSaved(tokensStored)
		return
	}
	if isHostSaveIdentityMismatch(retryErr) {
		s.clearPendingCredentialSave(key, nextStored)
	}
	emitHostLog(call, callbackID, "warn", "WorkBuddy failed to persist refreshed credential", map[string]any{
		"auth_index": rec.AuthIndex,
		"auth_id":    rec.Auth.ID,
		"error":      retryErr.Error(),
	})
}

func (s *Service) rememberPendingCredentialSave(key string, rec hostAuthRecord, nextAuth AuthData, next credential, call func(string, []byte) ([]byte, error)) {
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()
	if s.pendingSaves == nil {
		s.pendingSaves = make(map[string]pendingCredentialSave)
	}
	s.pendingSaves[key] = pendingCredentialSave{
		key:      key,
		rec:      rec,
		nextAuth: nextAuth,
		next:     next,
		call:     call,
	}
}

func (s *Service) clearPendingCredentialSave(key string, stored credential) {
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()
	pending, ok := s.pendingSaves[key]
	if !ok {
		return
	}
	if pending.next.AccessToken == stored.AccessToken && pending.next.RefreshToken == stored.RefreshToken {
		delete(s.pendingSaves, key)
	}
}

// saveFlushGate rejects new host callbacks once the close deadline passes and
// tracks callbacks that already started. Checking the gate and incrementing the
// active count happen under the same lock, so Close cannot return while a
// callback that passed the check is still about to enter the host.
type saveFlushGate struct {
	mu     sync.Mutex
	cond   *sync.Cond
	closed bool
	active int
}

func newSaveFlushGate() *saveFlushGate {
	gate := &saveFlushGate{}
	gate.cond = sync.NewCond(&gate.mu)
	return gate
}

func (g *saveFlushGate) wrap(call func(string, []byte) ([]byte, error)) func(string, []byte) ([]byte, error) {
	return func(method string, raw []byte) ([]byte, error) {
		g.mu.Lock()
		if g.closed {
			g.mu.Unlock()
			return nil, failure("service_closed", "WorkBuddy host callback is closed", 503)
		}
		g.active++
		g.mu.Unlock()
		defer func() {
			g.mu.Lock()
			g.active--
			if g.active == 0 {
				g.cond.Broadcast()
			}
			g.mu.Unlock()
		}()
		return call(method, raw)
	}
}

func (g *saveFlushGate) close() {
	g.mu.Lock()
	g.closed = true
	g.mu.Unlock()
}

func (g *saveFlushGate) accepting() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return !g.closed
}

func (g *saveFlushGate) closeAndWait() {
	g.mu.Lock()
	g.closed = true
	for g.active > 0 {
		g.cond.Wait()
	}
	g.mu.Unlock()
}

func (s *Service) flushPendingCredentialSaves() {
	s.pendingMu.Lock()
	pending := make([]pendingCredentialSave, 0, len(s.pendingSaves))
	for _, entry := range s.pendingSaves {
		pending = append(pending, entry)
	}
	s.pendingMu.Unlock()
	if len(pending) == 0 {
		return
	}
	gate := newSaveFlushGate()
	timer := time.AfterFunc(saveFlushTimeout, gate.close)
	defer timer.Stop()
	for _, entry := range pending {
		if !gate.accepting() {
			break
		}
		if entry.call == nil {
			continue
		}
		done := make(chan error, 1)
		gatedCall := gate.wrap(entry.call)
		go func(entry pendingCredentialSave, gatedCall func(string, []byte) ([]byte, error)) {
			_, err := hostAuthSaveCredential(gatedCall, entry.rec, entry.nextAuth)
			done <- err
		}(entry, gatedCall)
		// Wait even after the deadline: an already-started host callback cannot
		// be cancelled, and returning while it is still inside the host is unsafe.
		err := <-done
		if err == nil || isHostSaveIdentityMismatch(err) {
			s.clearPendingCredentialSave(entry.key, entry.next)
		}
	}
	gate.closeAndWait()
}

func emitHostLog(call func(string, []byte) ([]byte, error), callbackID, level, message string, fields map[string]any) {
	if call == nil {
		return
	}
	raw, err := json.Marshal(struct {
		HostCallbackID string         `json:"host_callback_id,omitempty"`
		Level          string         `json:"level"`
		Message        string         `json:"message"`
		Fields         map[string]any `json:"fields,omitempty"`
	}{
		HostCallbackID: callbackID,
		Level:          level,
		Message:        message,
		Fields:         fields,
	})
	if err != nil {
		return
	}
	_, _ = call("host.log", raw)
}
