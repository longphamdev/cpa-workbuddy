package plugin

import "strings"

const (
	workbuddyProvider          = "workbuddy"
	schedulerBuiltinRoundRobin = "round-robin"
)

type schedulerPickRequest struct {
	Provider   string
	Providers  []string
	Candidates []schedulerPickCandidate
}

type schedulerPickCandidate struct {
	ID       string
	Provider string
}

type schedulerPickResponse struct {
	AuthID          string `json:"AuthID,omitempty"`
	DelegateBuiltin string `json:"DelegateBuiltin,omitempty"`
	Handled         bool   `json:"Handled"`
}

func (r *Runtime) handleSchedulerPick(raw []byte) []byte {
	if !r.auth.RoundRobinEnabled() {
		return success(schedulerPickResponse{Handled: false})
	}
	var req schedulerPickRequest
	if err := decodeObject(raw, &req); err != nil {
		return Failure("invalid_request", err.Error(), 400)
	}
	return success(decideSchedulerPick(req))
}

func decideSchedulerPick(req schedulerPickRequest) schedulerPickResponse {
	if !isPureWorkBuddyPool(req) {
		return schedulerPickResponse{Handled: false}
	}
	return schedulerPickResponse{
		Handled:         true,
		DelegateBuiltin: schedulerBuiltinRoundRobin,
	}
}

func isPureWorkBuddyPool(req schedulerPickRequest) bool {
	provider := normalizeSchedulerProvider(req.Provider)
	if provider != "" && provider != workbuddyProvider {
		return false
	}
	if len(req.Providers) == 0 {
		return false
	}
	for _, value := range req.Providers {
		if normalizeSchedulerProvider(value) != workbuddyProvider {
			return false
		}
	}
	if len(req.Candidates) == 0 {
		return false
	}
	for _, candidate := range req.Candidates {
		if normalizeSchedulerProvider(candidate.Provider) != workbuddyProvider {
			return false
		}
	}
	return true
}

func normalizeSchedulerProvider(provider string) string {
	return strings.ToLower(strings.TrimSpace(provider))
}
