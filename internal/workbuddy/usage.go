package workbuddy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	maxRecentUsageEvents = 500
	usageRetentionWindow = 7 * 24 * time.Hour
	UsagePathEnv         = "CPA_WORKBUDDY_USAGE_PATH"
)

// TokenUsage captures normalized token counts for a single chat execution.
type TokenUsage struct {
	InputTokens  int64 `json:"input_tokens"`
	OutputTokens int64 `json:"output_tokens"`
	CachedTokens int64 `json:"cached_tokens,omitempty"`
	TotalTokens  int64 `json:"total_tokens"`
}

// tokenUsageFields holds the usage shapes used by OpenAI Chat, Anthropic
// Messages, and OpenAI Responses. Responses nests its usage object under the
// response.completed event's "response" field.
type tokenUsageFields struct {
	PromptTokens        int64 `json:"prompt_tokens"`
	CompletionTokens    int64 `json:"completion_tokens"`
	TotalTokens         int64 `json:"total_tokens"`
	InputTokens         int64 `json:"input_tokens"`
	OutputTokens        int64 `json:"output_tokens"`
	CacheReadInput      int64 `json:"cache_read_input_tokens"`
	CacheCreationInput  int64 `json:"cache_creation_input_tokens"`
	PromptTokensDetails *struct {
		CachedTokens int64 `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
	InputTokensDetails *struct {
		CachedTokens int64 `json:"cached_tokens"`
	} `json:"input_tokens_details"`
}

// UsageEvent records one completed chat execution for runtime usage statistics.
type UsageEvent struct {
	ID               string     `json:"id"`
	Timestamp        time.Time  `json:"timestamp"`
	AuthIndex        string     `json:"auth_index"`
	AccountLabel     string     `json:"account_label,omitempty"`
	Site             string     `json:"site"`
	Model            string     `json:"model"`
	Streaming        bool       `json:"streaming"`
	Status           string     `json:"status"` // success | error
	IsFree           bool       `json:"is_free,omitempty"`
	DurationMs       int64      `json:"duration_ms"`
	Usage            TokenUsage `json:"usage"`
	CreditFactor     float64    `json:"credit_factor,omitempty"`
	EstimatedCredits float64    `json:"estimated_credits,omitempty"`
	Error            string     `json:"error,omitempty"`
}

// ModelUsageSummary aggregates runtime usage and credit factor metadata per model.
type ModelUsageSummary struct {
	Model            string     `json:"model"`
	DisplayName      string     `json:"display_name,omitempty"`
	Site             string     `json:"site"`
	CreditFactor     float64    `json:"credit_factor"`
	IsFree           bool       `json:"is_free"`
	Requests         int64      `json:"requests"`
	SuccessCount     int64      `json:"success_count"`
	ErrorCount       int64      `json:"error_count"`
	InputTokens      int64      `json:"input_tokens"`
	OutputTokens     int64      `json:"output_tokens"`
	CachedTokens     int64      `json:"cached_tokens,omitempty"`
	TotalTokens      int64      `json:"total_tokens"`
	EstimatedCredits float64    `json:"estimated_credits"`
	LastUsedAt       *time.Time `json:"last_used_at,omitempty"`
}

// AccountUsageSummary aggregates runtime usage alongside the latest quota snapshot for one account.
type AccountUsageSummary struct {
	AuthIndex        string         `json:"auth_index"`
	Label            string         `json:"label"`
	Site             string         `json:"site"`
	Scope            string         `json:"scope"`
	PlanName         string         `json:"plan_name,omitempty"`
	IsPaid           bool           `json:"is_paid"`
	Requests         int64          `json:"requests"`
	SuccessCount     int64          `json:"success_count" `
	ErrorCount       int64          `json:"error_count"`
	InputTokens      int64          `json:"input_tokens"`
	OutputTokens     int64          `json:"output_tokens"`
	TotalTokens      int64          `json:"total_tokens"`
	EstimatedCredits float64        `json:"estimated_credits"`
	LastUsedAt       *time.Time     `json:"last_used_at,omitempty"`
	Quota            *QuotaSnapshot `json:"quota,omitempty"`
	// Error explains a failed lookup. Without Quota the balance is unknown.
	Error string `json:"error,omitempty"`
}

// SiteCreditSummary aggregates credit balances and runtime usage per WorkBuddy site.
type SiteCreditSummary struct {
	Site             string  `json:"site"`
	AccountCount     int     `json:"account_count"`
	TotalCredits     float64 `json:"total_credits"`
	UsedCredits      float64 `json:"used_credits"`
	RemainingCredits float64 `json:"remaining_credits"`
	ExpiringCredits  float64 `json:"expiring_credits"`
	UsagePercent     float64 `json:"usage_percent"`
	Requests         int64   `json:"requests"`
	TotalTokens      int64   `json:"total_tokens"`
}

// UsageOverviewSummary provides top-level KPIs for the usage and credit statistics page.
type UsageOverviewSummary struct {
	TotalAccounts     int     `json:"total_accounts"`
	ActiveAccounts    int     `json:"active_accounts"`
	TotalCredits      float64 `json:"total_credits"`
	UsedCredits       float64 `json:"used_credits"`
	RemainingCredits  float64 `json:"remaining_credits"`
	ExpiringCredits   float64 `json:"expiring_credits"`
	UsagePercent      float64 `json:"usage_percent"`
	TotalRequests     int64   `json:"total_requests"`
	SuccessRequests   int64   `json:"success_requests"`
	ErrorRequests     int64   `json:"error_requests"`
	TotalInputTokens  int64   `json:"total_input_tokens"`
	TotalOutputTokens int64   `json:"total_output_tokens"`
	TotalTokens       int64   `json:"total_tokens"`
	EstimatedCredits  float64 `json:"estimated_credits"`
	ActiveModels      int     `json:"active_models"`
}

// UsageStatisticsResponse is returned by GET /v0/management/plugins/cpa-workbuddy/usage.
type UsageStatisticsResponse struct {
	GeneratedAt  time.Time             `json:"generated_at"`
	Overview     UsageOverviewSummary  `json:"overview"`
	Sites        []SiteCreditSummary   `json:"sites"`
	Accounts     []AccountUsageSummary `json:"accounts"`
	Models       []ModelUsageSummary   `json:"models"`
	RecentEvents []UsageEvent          `json:"recent_events"`
	// StorageError is set while usage history is not being saved to disk.
	StorageError string `json:"storage_error,omitempty"`
}

type usageTracker struct {
	mu       sync.RWMutex
	seq      atomic.Uint64
	filePath string
	saveMu   sync.Mutex // serializes saves; taken before mu
	saveErr  error      // last save or load failure
	blocked  bool       // the existing file could not be read, so never replace it
	models   map[string]*ModelUsageSummary
	account  map[string]*AccountUsageSummary
	events   []UsageEvent
}

func newUsageTracker() *usageTracker {
	return &usageTracker{
		models:  make(map[string]*ModelUsageSummary),
		account: make(map[string]*AccountUsageSummary),
		events:  make([]UsageEvent, 0, maxRecentUsageEvents),
	}
}

// DefaultUsagePath returns the standalone compact JSON usage cache file path.
func DefaultUsagePath() string {
	if override := strings.TrimSpace(os.Getenv(UsagePathEnv)); override != "" {
		return override
	}
	if testing.Testing() {
		return ""
	}
	return filepath.Join("data", "cpa-workbuddy", "usage.json")
}

func (u *usageTracker) setPathAndLoad(path string) {
	if u == nil {
		return
	}
	trimmed := strings.TrimSpace(path)
	u.mu.Lock()
	u.filePath = trimmed
	u.mu.Unlock()
	if trimmed == "" {
		return
	}
	err := u.loadFromFile(trimmed)
	u.mu.Lock()
	defer u.mu.Unlock()
	u.saveErr, u.blocked = err, err != nil
}

func (u *usageTracker) storageError() string {
	u.mu.RLock()
	defer u.mu.RUnlock()
	if u.saveErr == nil {
		return ""
	}
	return u.saveErr.Error()
}

// reset clears the statistics on disk first. If that fails nothing is cleared,
// because the old history would come back after a restart.
func (u *usageTracker) reset() error {
	if u == nil {
		return nil
	}
	u.saveMu.Lock()
	defer u.saveMu.Unlock()
	u.mu.RLock()
	path, blocked, saveErr := u.filePath, u.blocked, u.saveErr
	u.mu.RUnlock()
	if blocked {
		return saveErr
	}
	if path != "" {
		if err := writeUsageFile(path, persistedUsageStore{Version: 1, Seq: u.seq.Load()}); err != nil {
			return err
		}
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	u.saveErr = nil
	u.models = make(map[string]*ModelUsageSummary)
	u.account = make(map[string]*AccountUsageSummary)
	u.events = u.events[:0]
	return nil
}

func (u *usageTracker) record(ev UsageEvent) {
	if u == nil {
		return
	}
	if ev.Timestamp.IsZero() {
		ev.Timestamp = time.Now().UTC()
	}
	if ev.ID == "" {
		ev.ID = fmt.Sprintf("req-%d", u.seq.Add(1))
	}
	if ev.Usage.TotalTokens == 0 && (ev.Usage.InputTokens > 0 || ev.Usage.OutputTokens > 0) {
		ev.Usage.TotalTokens = ev.Usage.InputTokens + ev.Usage.OutputTokens
	}
	if ev.Status == "" {
		ev.Status = "success"
	}

	u.mu.Lock()

	modelKey := ev.Site + "|" + ev.Model
	ms := u.models[modelKey]
	if ms == nil {
		ms = &ModelUsageSummary{
			Model:        ev.Model,
			Site:         ev.Site,
			CreditFactor: ev.CreditFactor,
			IsFree:       false,
		}
		u.models[modelKey] = ms
	}
	if ev.CreditFactor > 0 || ev.IsFree {
		ms.CreditFactor = ev.CreditFactor
		ms.IsFree = ev.IsFree
	}
	ms.Requests++
	if ev.Status == "success" {
		ms.SuccessCount++
	} else {
		ms.ErrorCount++
	}
	ms.InputTokens += ev.Usage.InputTokens
	ms.OutputTokens += ev.Usage.OutputTokens
	ms.CachedTokens += ev.Usage.CachedTokens
	ms.TotalTokens += ev.Usage.TotalTokens
	ms.EstimatedCredits += ev.EstimatedCredits
	ts := ev.Timestamp
	ms.LastUsedAt = &ts

	if ev.AuthIndex != "" {
		as := u.account[ev.AuthIndex]
		if as == nil {
			as = &AccountUsageSummary{
				AuthIndex: ev.AuthIndex,
				Label:     ev.AccountLabel,
				Site:      ev.Site,
			}
			u.account[ev.AuthIndex] = as
		}
		if ev.AccountLabel != "" {
			as.Label = ev.AccountLabel
		}
		as.Requests++
		if ev.Status == "success" {
			as.SuccessCount++
		} else {
			as.ErrorCount++
		}
		as.InputTokens += ev.Usage.InputTokens
		as.OutputTokens += ev.Usage.OutputTokens
		as.TotalTokens += ev.Usage.TotalTokens
		as.EstimatedCredits += ev.EstimatedCredits
		as.LastUsedAt = &ts
	}

	if len(u.events) >= maxRecentUsageEvents {
		copy(u.events, u.events[1:])
		u.events[len(u.events)-1] = ev
	} else {
		u.events = append(u.events, ev)
	}
	u.pruneLocked(time.Now().UTC())
	u.mu.Unlock()
	u.save()
}

func (u *usageTracker) pruneLocked(now time.Time) {
	cutoff := now.Add(-usageRetentionWindow)
	kept := u.events[:0]
	for _, ev := range u.events {
		if !ev.Timestamp.IsZero() && ev.Timestamp.Before(cutoff) {
			continue
		}
		kept = append(kept, ev)
	}
	if len(kept) > maxRecentUsageEvents {
		kept = kept[len(kept)-maxRecentUsageEvents:]
	}
	u.events = kept
	for k, ms := range u.models {
		if ms.LastUsedAt != nil && ms.LastUsedAt.Before(cutoff) {
			delete(u.models, k)
		}
	}
	for k, as := range u.account {
		if as.LastUsedAt != nil && as.LastUsedAt.Before(cutoff) {
			delete(u.account, k)
		}
	}
}

type persistedAccountRef struct {
	AuthIndex string `json:"a"`
	Label     string `json:"l,omitempty"`
	SiteIdx   int    `json:"s"`
}

type persistedModelSummary struct {
	ModelIdx         int        `json:"m"`
	DisplayName      string     `json:"d,omitempty"`
	SiteIdx          int        `json:"s"`
	CreditFactor     float64    `json:"cf,omitempty"`
	IsFree           bool       `json:"f,omitempty"`
	Requests         int64      `json:"r"`
	SuccessCount     int64      `json:"ok"`
	ErrorCount       int64      `json:"err,omitempty"`
	InputTokens      int64      `json:"in"`
	OutputTokens     int64      `json:"out"`
	CachedTokens     int64      `json:"ca,omitempty"`
	TotalTokens      int64      `json:"tot"`
	EstimatedCredits float64    `json:"ec,omitempty"`
	LastUsedAt       *time.Time `json:"lu,omitempty"`
}

type persistedAccountSummary struct {
	AccountIdx       int        `json:"a"`
	Requests         int64      `json:"r"`
	SuccessCount     int64      `json:"ok"`
	ErrorCount       int64      `json:"err,omitempty"`
	InputTokens      int64      `json:"in"`
	OutputTokens     int64      `json:"out"`
	TotalTokens      int64      `json:"tot"`
	EstimatedCredits float64    `json:"ec,omitempty"`
	LastUsedAt       *time.Time `json:"lu,omitempty"`
}

type persistedUsageEvent struct {
	ID               string     `json:"id"`
	Timestamp        time.Time  `json:"t"`
	AccountIdx       int        `json:"a"`
	SiteIdx          int        `json:"s"`
	ModelIdx         int        `json:"m"`
	Streaming        bool       `json:"st,omitempty"`
	StatusIdx        int        `json:"stx"`
	IsFree           bool       `json:"f,omitempty"`
	DurationMs       int64      `json:"ms"`
	Usage            TokenUsage `json:"u"`
	CreditFactor     float64    `json:"cf,omitempty"`
	EstimatedCredits float64    `json:"ec,omitempty"`
	Error            string     `json:"e,omitempty"`
}

type persistedUsageStore struct {
	Version          int                       `json:"v"`
	Seq              uint64                    `json:"seq"`
	Sites            []string                  `json:"sites"`
	Models           []string                  `json:"models"`
	Statuses         []string                  `json:"statuses"`
	Accounts         []persistedAccountRef     `json:"accounts"`
	ModelSummaries   []persistedModelSummary   `json:"ms,omitempty"`
	AccountSummaries []persistedAccountSummary `json:"as,omitempty"`
	Events           []persistedUsageEvent     `json:"events,omitempty"`
}

// save writes the current statistics. Taking the snapshot inside saveMu means a
// slow save can never replace a newer one.
func (u *usageTracker) save() {
	u.saveMu.Lock()
	defer u.saveMu.Unlock()
	u.mu.RLock()
	path, blocked := u.filePath, u.blocked
	u.mu.RUnlock()
	if path == "" || blocked {
		return
	}
	err := writeUsageFile(path, u.document())
	u.mu.Lock()
	defer u.mu.Unlock()
	u.saveErr = err
}

func (u *usageTracker) document() persistedUsageStore {
	u.mu.RLock()
	defer u.mu.RUnlock()
	siteIdx := make(map[string]int)
	modelIdx := make(map[string]int)
	statusIdx := make(map[string]int)
	accountIdx := make(map[string]int)

	var sites, models, statuses []string
	var accounts []persistedAccountRef

	intern := func(m map[string]int, list *[]string, val string) int {
		if idx, ok := m[val]; ok {
			return idx
		}
		idx := len(*list)
		m[val] = idx
		*list = append(*list, val)
		return idx
	}
	internAccount := func(authIndex, label, site string) int {
		if authIndex == "" {
			return -1
		}
		if idx, ok := accountIdx[authIndex]; ok {
			if label != "" && accounts[idx].Label == "" {
				accounts[idx].Label = label
			}
			return idx
		}
		idx := len(accounts)
		accountIdx[authIndex] = idx
		accounts = append(accounts, persistedAccountRef{
			AuthIndex: authIndex,
			Label:     label,
			SiteIdx:   intern(siteIdx, &sites, site),
		})
		return idx
	}

	doc := persistedUsageStore{
		Version: 1,
		Seq:     u.seq.Load(),
	}
	for _, ms := range u.models {
		doc.ModelSummaries = append(doc.ModelSummaries, persistedModelSummary{
			ModelIdx:         intern(modelIdx, &models, ms.Model),
			DisplayName:      ms.DisplayName,
			SiteIdx:          intern(siteIdx, &sites, ms.Site),
			CreditFactor:     ms.CreditFactor,
			IsFree:           ms.IsFree,
			Requests:         ms.Requests,
			SuccessCount:     ms.SuccessCount,
			ErrorCount:       ms.ErrorCount,
			InputTokens:      ms.InputTokens,
			OutputTokens:     ms.OutputTokens,
			CachedTokens:     ms.CachedTokens,
			TotalTokens:      ms.TotalTokens,
			EstimatedCredits: ms.EstimatedCredits,
			LastUsedAt:       ms.LastUsedAt,
		})
	}
	for _, as := range u.account {
		aIdx := internAccount(as.AuthIndex, as.Label, as.Site)
		doc.AccountSummaries = append(doc.AccountSummaries, persistedAccountSummary{
			AccountIdx:       aIdx,
			Requests:         as.Requests,
			SuccessCount:     as.SuccessCount,
			ErrorCount:       as.ErrorCount,
			InputTokens:      as.InputTokens,
			OutputTokens:     as.OutputTokens,
			TotalTokens:      as.TotalTokens,
			EstimatedCredits: as.EstimatedCredits,
			LastUsedAt:       as.LastUsedAt,
		})
	}
	for _, ev := range u.events {
		doc.Events = append(doc.Events, persistedUsageEvent{
			ID:               ev.ID,
			Timestamp:        ev.Timestamp,
			AccountIdx:       internAccount(ev.AuthIndex, ev.AccountLabel, ev.Site),
			SiteIdx:          intern(siteIdx, &sites, ev.Site),
			ModelIdx:         intern(modelIdx, &models, ev.Model),
			Streaming:        ev.Streaming,
			StatusIdx:        intern(statusIdx, &statuses, ev.Status),
			IsFree:           ev.IsFree,
			DurationMs:       ev.DurationMs,
			Usage:            ev.Usage,
			CreditFactor:     ev.CreditFactor,
			EstimatedCredits: ev.EstimatedCredits,
			Error:            ev.Error,
		})
	}
	doc.Sites = sites
	doc.Models = models
	doc.Statuses = statuses
	doc.Accounts = accounts
	return doc
}

func writeUsageFile(path string, doc persistedUsageStore) error {
	data, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".usage-*.json.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func (u *usageTracker) loadFromFile(path string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	var doc persistedUsageStore
	if err := json.Unmarshal(raw, &doc); err != nil {
		// Keep the damaged file for recovery and start a new history.
		backup := path + ".damaged-" + time.Now().UTC().Format("20060102T150405.000000000")
		if renameErr := os.Rename(path, backup); renameErr != nil {
			return fmt.Errorf("usage history is damaged and could not be set aside: %w", errors.Join(err, renameErr))
		}
		log.Printf("WorkBuddy usage history was damaged (%v); it was kept as %s and a new history was started", err, backup)
		return nil
	}
	lookup := func(list []string, idx int) string {
		if idx >= 0 && idx < len(list) {
			return list[idx]
		}
		return ""
	}

	u.mu.Lock()
	defer u.mu.Unlock()
	if doc.Seq > u.seq.Load() {
		u.seq.Store(doc.Seq)
	}
	u.models = make(map[string]*ModelUsageSummary, len(doc.ModelSummaries))
	for _, ms := range doc.ModelSummaries {
		site := lookup(doc.Sites, ms.SiteIdx)
		model := lookup(doc.Models, ms.ModelIdx)
		u.models[site+"|"+model] = &ModelUsageSummary{
			Model:            model,
			DisplayName:      ms.DisplayName,
			Site:             site,
			CreditFactor:     ms.CreditFactor,
			IsFree:           ms.IsFree,
			Requests:         ms.Requests,
			SuccessCount:     ms.SuccessCount,
			ErrorCount:       ms.ErrorCount,
			InputTokens:      ms.InputTokens,
			OutputTokens:     ms.OutputTokens,
			CachedTokens:     ms.CachedTokens,
			TotalTokens:      ms.TotalTokens,
			EstimatedCredits: ms.EstimatedCredits,
			LastUsedAt:       ms.LastUsedAt,
		}
	}
	u.account = make(map[string]*AccountUsageSummary, len(doc.AccountSummaries))
	for _, as := range doc.AccountSummaries {
		if as.AccountIdx < 0 || as.AccountIdx >= len(doc.Accounts) {
			continue
		}
		ref := doc.Accounts[as.AccountIdx]
		u.account[ref.AuthIndex] = &AccountUsageSummary{
			AuthIndex:        ref.AuthIndex,
			Label:            ref.Label,
			Site:             lookup(doc.Sites, ref.SiteIdx),
			Requests:         as.Requests,
			SuccessCount:     as.SuccessCount,
			ErrorCount:       as.ErrorCount,
			InputTokens:      as.InputTokens,
			OutputTokens:     as.OutputTokens,
			TotalTokens:      as.TotalTokens,
			EstimatedCredits: as.EstimatedCredits,
			LastUsedAt:       as.LastUsedAt,
		}
	}
	u.events = make([]UsageEvent, 0, len(doc.Events))
	for _, ev := range doc.Events {
		var authIndex, accountLabel string
		if ev.AccountIdx >= 0 && ev.AccountIdx < len(doc.Accounts) {
			authIndex = doc.Accounts[ev.AccountIdx].AuthIndex
			accountLabel = doc.Accounts[ev.AccountIdx].Label
		}
		u.events = append(u.events, UsageEvent{
			ID:               ev.ID,
			Timestamp:        ev.Timestamp,
			AuthIndex:        authIndex,
			AccountLabel:     accountLabel,
			Site:             lookup(doc.Sites, ev.SiteIdx),
			Model:            lookup(doc.Models, ev.ModelIdx),
			Streaming:        ev.Streaming,
			Status:           lookup(doc.Statuses, ev.StatusIdx),
			IsFree:           ev.IsFree,
			DurationMs:       ev.DurationMs,
			Usage:            ev.Usage,
			CreditFactor:     ev.CreditFactor,
			EstimatedCredits: ev.EstimatedCredits,
			Error:            ev.Error,
		})
	}
	u.pruneLocked(time.Now().UTC())
	return nil
}

func (u *usageTracker) snapshot() (models []ModelUsageSummary, accounts map[string]AccountUsageSummary, events []UsageEvent) {
	if u == nil {
		return nil, map[string]AccountUsageSummary{}, nil
	}
	u.mu.RLock()
	defer u.mu.RUnlock()

	models = make([]ModelUsageSummary, 0, len(u.models))
	for _, m := range u.models {
		models = append(models, *m)
	}
	sort.Slice(models, func(i, j int) bool {
		if models[i].Requests != models[j].Requests {
			return models[i].Requests > models[j].Requests
		}
		if models[i].TotalTokens != models[j].TotalTokens {
			return models[i].TotalTokens > models[j].TotalTokens
		}
		return models[i].Model < models[j].Model
	})

	accounts = make(map[string]AccountUsageSummary, len(u.account))
	for k, v := range u.account {
		accounts[k] = *v
	}

	events = make([]UsageEvent, len(u.events))
	for i := range u.events {
		events[len(u.events)-1-i] = u.events[i]
	}
	return models, accounts, events
}

func (s *Service) buildUsageStatistics(ctx context.Context, callbackID string, call func(string, []byte) ([]byte, error), refresh bool) (UsageStatisticsResponse, error) {
	dash, err := s.buildDashboard(ctx, callbackID, call, refresh, "")
	if err != nil {
		return UsageStatisticsResponse{}, err
	}

	trackedModels, trackedAccounts, recentEvents := s.usage.snapshot()
	catalogBySite := make(map[string]map[string]CatalogModel)

	siteMap := map[string]*SiteCreditSummary{
		"workbuddy":    {Site: "workbuddy"},
		"workbuddy-ai": {Site: "workbuddy-ai"},
	}

	var overview UsageOverviewSummary
	accounts := make([]AccountUsageSummary, 0, len(dash.Accounts))
	for _, acc := range dash.Accounts {
		overview.TotalAccounts++
		if !acc.Disabled && !acc.Unavailable {
			overview.ActiveAccounts++
		}

		summary := AccountUsageSummary{
			AuthIndex: acc.AuthIndex,
			Label:     acc.Label,
			Site:      acc.Site,
			Scope:     acc.Scope,
			Quota:     acc.Quota,
			Error:     acc.Error,
		}
		if acc.Quota != nil {
			summary.PlanName = acc.Quota.PlanName
			summary.IsPaid = acc.Quota.IsPaid
		}
		tracked, ok := trackedAccounts[acc.ID]
		if !ok {
			tracked, ok = trackedAccounts[acc.AuthIndex]
		}
		if ok {
			summary.Requests = tracked.Requests
			summary.SuccessCount = tracked.SuccessCount
			summary.ErrorCount = tracked.ErrorCount
			summary.InputTokens = tracked.InputTokens
			summary.OutputTokens = tracked.OutputTokens
			summary.TotalTokens = tracked.TotalTokens
			summary.EstimatedCredits = math.Round(tracked.EstimatedCredits*100) / 100
			summary.LastUsedAt = tracked.LastUsedAt
		}
		accounts = append(accounts, summary)
		for i := range recentEvents {
			if recentEvents[i].AuthIndex == acc.ID || recentEvents[i].AuthIndex == acc.AuthIndex {
				if acc.Label != "" {
					recentEvents[i].AccountLabel = acc.Label
				}
			}
		}
		if rec, rErr := s.resolveAuthRecord(ctx, callbackID, call, acc.AuthIndex, nil); rErr == nil && rec.Stored.ModelSnapshot != nil {
			byModel := catalogBySite[acc.Site]
			if byModel == nil {
				byModel = make(map[string]CatalogModel)
				catalogBySite[acc.Site] = byModel
			}
			for _, cm := range rec.Stored.ModelSnapshot.Models {
				key := normalizeModelKey(cm.ID)
				if key != "" {
					byModel[key] = cm
				}
			}
		}

		sc := siteMap[acc.Site]
		if sc == nil {
			sc = &SiteCreditSummary{Site: acc.Site}
			siteMap[acc.Site] = sc
		}
		sc.AccountCount++
		sc.Requests += summary.Requests
		sc.TotalTokens += summary.TotalTokens

		if acc.Quota != nil {
			overview.TotalCredits += acc.Quota.Total
			overview.UsedCredits += acc.Quota.Used
			overview.RemainingCredits += acc.Quota.Remaining
			overview.ExpiringCredits += acc.Quota.ExpiringAmt

			sc.TotalCredits += acc.Quota.Total
			sc.UsedCredits += acc.Quota.Used
			sc.RemainingCredits += acc.Quota.Remaining
			sc.ExpiringCredits += acc.Quota.ExpiringAmt
		}
	}

	if overview.TotalCredits > 0 {
		overview.UsagePercent = math.Round((overview.UsedCredits/overview.TotalCredits)*1000) / 10
	}

	sites := make([]SiteCreditSummary, 0, len(siteMap))
	for _, siteID := range []string{"workbuddy", "workbuddy-ai"} {
		if sc := siteMap[siteID]; sc != nil {
			if sc.TotalCredits > 0 {
				sc.UsagePercent = math.Round((sc.UsedCredits/sc.TotalCredits)*1000) / 10
			}
			sites = append(sites, *sc)
		}
	}

	for i := range trackedModels {
		m := &trackedModels[i]
		if cm, ok := findCatalogModel(catalogBySite, m.Site, m.Model); ok {
			if cm.Name != "" {
				m.DisplayName = cm.Name
			}
			if cm.CreditRate != nil {
				m.CreditFactor = *cm.CreditRate
			}
			if cm.Free != nil {
				m.IsFree = *cm.Free
			}
		}
		// The rate above is today's. The estimate adds up the rates that applied
		// when the requests were made.
		m.EstimatedCredits = math.Round(m.EstimatedCredits*100) / 100
		overview.TotalRequests += m.Requests
		overview.SuccessRequests += m.SuccessCount
		overview.ErrorRequests += m.ErrorCount
		overview.TotalInputTokens += m.InputTokens
		overview.TotalOutputTokens += m.OutputTokens
		overview.TotalTokens += m.TotalTokens
		overview.EstimatedCredits += m.EstimatedCredits
	}
	overview.EstimatedCredits = math.Round(overview.EstimatedCredits*100) / 100
	overview.ActiveModels = len(trackedModels)
	for i := range recentEvents {
		if recentEvents[i].IsFree || recentEvents[i].CreditFactor > 0 {
			continue // the rate was recorded with the request
		}
		// v0.2.3 recorded no rate: show today's, but do not estimate credits.
		if cm, ok := findCatalogModel(catalogBySite, recentEvents[i].Site, recentEvents[i].Model); ok {
			if cm.CreditRate != nil {
				recentEvents[i].CreditFactor = *cm.CreditRate
			}
			if cm.Free != nil && *cm.Free {
				recentEvents[i].IsFree = true
			}
		}
	}

	return UsageStatisticsResponse{
		GeneratedAt:  time.Now().UTC(),
		Overview:     overview,
		Sites:        sites,
		Accounts:     accounts,
		Models:       trackedModels,
		RecentEvents: recentEvents,
		StorageError: s.usage.storageError(),
	}, nil
}

func extractTokenUsageFromPayload(payload []byte) (TokenUsage, bool) {
	trimmed := bytes.TrimSpace(payload)
	if len(trimmed) == 0 {
		return TokenUsage{}, false
	}
	if json.Valid(trimmed) {
		return extractTokenUsageFromJSON(trimmed)
	}
	// Translated downstream frames can start with event:, id:, or retry:
	// lines before their data: line. Use the SSE decoder rather than requiring
	// the payload itself to start with "data:".
	var decoder eventStreamDecoder
	var merged TokenUsage
	var found bool
	frame := append(append([]byte(nil), trimmed...), '\n', '\n')
	if _, err := decoder.feed(frame, func(event streamEvent) (bool, error) {
		if !event.hasData {
			return false, nil
		}
		if u, ok := extractTokenUsageFromJSON(event.data); ok {
			if found {
				merged = mergeTokenUsage(merged, u)
			} else {
				merged = u
			}
			found = true
		}
		return false, nil
	}, func() error {
		return fmt.Errorf("usage SSE event exceeds %d bytes", chatEventLimit)
	}); err != nil {
		return TokenUsage{}, false
	}
	return merged, found
}

func extractTokenUsageFromJSON(data []byte) (TokenUsage, bool) {
	var root struct {
		Usage   *tokenUsageFields `json:"usage"`
		Message *struct {
			Usage *tokenUsageFields `json:"usage"`
		} `json:"message"`
		Response *struct {
			Usage *tokenUsageFields `json:"usage"`
		} `json:"response"`
		Gemini *struct {
			Prompt     int64 `json:"promptTokenCount"`
			Candidates int64 `json:"candidatesTokenCount"`
			Cached     int64 `json:"cachedContentTokenCount"`
			Total      int64 `json:"totalTokenCount"`
		} `json:"usageMetadata"`
	}
	if err := json.Unmarshal(data, &root); err != nil {
		return TokenUsage{}, false
	}
	if root.Usage != nil {
		if usage, ok := tokenUsageFromFields(root.Usage); ok {
			return usage, true
		}
	}
	if root.Message != nil && root.Message.Usage != nil {
		if usage, ok := tokenUsageFromFields(root.Message.Usage); ok {
			return usage, true
		}
	}
	if root.Response != nil && root.Response.Usage != nil {
		if usage, ok := tokenUsageFromFields(root.Response.Usage); ok {
			return usage, true
		}
	}
	// Both Gemini translators count thinking inside candidatesTokenCount.
	if g := root.Gemini; g != nil {
		return tokenUsageFromFields(&tokenUsageFields{
			PromptTokens: g.Prompt, CompletionTokens: g.Candidates, TotalTokens: g.Total, CacheReadInput: g.Cached,
		})
	}
	return TokenUsage{}, false
}

func tokenUsageFromFields(fields *tokenUsageFields) (TokenUsage, bool) {
	if fields == nil {
		return TokenUsage{}, false
	}
	in := fields.PromptTokens
	if in == 0 {
		in = fields.InputTokens
		// Claude reports cached input separately and has no total. The OpenAI
		// shapes already include it.
		if fields.TotalTokens == 0 {
			in += fields.CacheReadInput + fields.CacheCreationInput
		}
	}
	out := fields.CompletionTokens
	if out == 0 {
		out = fields.OutputTokens
	}
	cached := fields.CacheReadInput
	if cached == 0 && fields.PromptTokensDetails != nil {
		cached = fields.PromptTokensDetails.CachedTokens
	}
	if cached == 0 && fields.InputTokensDetails != nil {
		cached = fields.InputTokensDetails.CachedTokens
	}
	total := fields.TotalTokens
	if total == 0 {
		total = in + out
	}
	if in > 0 || out > 0 || total > 0 || cached > 0 {
		return TokenUsage{
			InputTokens:  in,
			OutputTokens: out,
			CachedTokens: cached,
			TotalTokens:  total,
		}, true
	}
	return TokenUsage{}, false
}

// mergeTokenUsage combines fields observed in separate streaming frames.
// Anthropic emits input and cache usage in message_start and output usage in
// message_delta, so replacing the whole struct would discard earlier fields.
func mergeTokenUsage(current, next TokenUsage) TokenUsage {
	merged := current
	if next.InputTokens > merged.InputTokens {
		merged.InputTokens = next.InputTokens
	}
	if next.OutputTokens > merged.OutputTokens {
		merged.OutputTokens = next.OutputTokens
	}
	if next.CachedTokens > merged.CachedTokens {
		merged.CachedTokens = next.CachedTokens
	}
	if total := merged.InputTokens + merged.OutputTokens; total > merged.TotalTokens {
		merged.TotalTokens = total
	}
	if next.TotalTokens > merged.TotalTokens {
		merged.TotalTokens = next.TotalTokens
	}
	return merged
}

// recordedCreditRate returns the multiplier that applies to a request now, and
// whether the catalog lists the model as free. An unknown rate is 0, false.
func recordedCreditRate(model *CatalogModel) (rate float64, free bool) {
	if model == nil {
		return 0, false
	}
	if model.Free != nil && *model.Free || model.CreditRate != nil && *model.CreditRate == 0 {
		return 0, true
	}
	if model.CreditRate != nil {
		rate = *model.CreditRate
	}
	return rate, false
}

func normalizeModelKey(modelID string) string {
	m := strings.ToLower(strings.TrimSpace(modelID))
	m = strings.TrimPrefix(m, "wb-ai/")
	m = strings.TrimPrefix(m, "wb/")
	return m
}

func findCatalogModel(catalogBySite map[string]map[string]CatalogModel, siteID, modelID string) (CatalogModel, bool) {
	key := normalizeModelKey(modelID)
	if key == "" {
		return CatalogModel{}, false
	}
	if byModel := catalogBySite[siteID]; byModel != nil {
		if cm, ok := byModel[key]; ok {
			return cm, true
		}
	}
	for _, byModel := range catalogBySite {
		if cm, ok := byModel[key]; ok {
			return cm, true
		}
	}
	return CatalogModel{}, false
}
