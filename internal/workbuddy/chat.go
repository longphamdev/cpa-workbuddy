package workbuddy

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"sync"
	"time"
)

// ExecutorResponse follows CPA's non-streaming executor response schema.
type ExecutorResponse struct {
	Payload  []byte
	Headers  map[string][]string
	Metadata map[string]any
}

type executorStreamResponse struct {
	Headers map[string][]string `json:"headers"`
}

type streamReference struct {
	StreamID    string             `json:"stream_id"`
	Error       string             `json:"error,omitempty"`
	ErrorDetail *streamErrorDetail `json:"error_detail,omitempty"`
}

// streamErrorDetail lets CPA apply status, cooldown and failover rules to a
// failed stream. Hosts without support for it still read streamReference.Error.
type streamErrorDetail struct {
	Code              string `json:"code"`
	Message           string `json:"message"`
	HTTPStatus        int    `json:"http_status,omitempty"`
	RetryAfterSeconds int64  `json:"retry_after_seconds,omitempty"`
	CredentialScoped  bool   `json:"credential_scoped,omitempty"`
}

type chatLease struct {
	call       func(string, []byte) ([]byte, error)
	upstream   string
	downstream string
	callbackID string
	upOnce     sync.Once
	upErr      error
	downOnce   sync.Once
	downErr    error
}

func hostRPC(call func(string, []byte) ([]byte, error), method string, req, target any) error {
	if call == nil {
		return failure("host_unavailable", "host callback is unavailable", 503)
	}
	raw, err := json.Marshal(req)
	if err != nil {
		return failure("internal_error", "cannot encode host callback request", 500)
	}
	reply, err := call(method, raw)
	if err != nil {
		return failure("host_callback_failed", "host callback failed", 502)
	}
	var envelope struct {
		OK     bool            `json:"ok"`
		Result json.RawMessage `json:"result"`
	}
	if json.Unmarshal(reply, &envelope) != nil || !envelope.OK || (target != nil && json.Unmarshal(envelope.Result, target) != nil) {
		return failure("host_callback_failed", "host returned an invalid callback response", 502)
	}
	return nil
}

func requestCancelledFailure() error {
	return failure("request_cancelled", "WorkBuddy request was cancelled or expired", 408)
}

func isRequestCancelled(err error) bool {
	detail, ok := errors.AsType[*Error](err)
	return ok && detail.Code == "request_cancelled"
}

// hostRPCContext preserves cancellation as the request outcome when the host
// returns an error because the pending callback was cancelled or expired.
func hostRPCContext(ctx context.Context, call func(string, []byte) ([]byte, error), method string, req, target any) error {
	err := hostRPC(call, method, req, target)
	if err != nil && ctx != nil && ctx.Err() != nil {
		return requestCancelledFailure()
	}
	return err
}

func (lease *chatLease) closeUpstream() error {
	lease.upOnce.Do(func() {
		lease.upErr = hostRPC(lease.call, "host.http.stream_close", streamReference{StreamID: lease.upstream}, nil)
	})
	return lease.upErr
}

func (lease *chatLease) closeDownstream(err error) error {
	if lease.downstream == "" {
		return nil
	}
	lease.downOnce.Do(func() {
		ref := streamReference{StreamID: lease.downstream}
		if err != nil {
			ref.Error = err.Error()
			// A cancelled request says nothing about the account, so it carries
			// no status that the host could turn into a cooldown.
			if detail, ok := errors.AsType[*Error](err); ok && detail.Code != "request_cancelled" {
				seconds, _ := detail.RetryAfterSeconds()
				ref.ErrorDetail = &streamErrorDetail{detail.Code, detail.Message, detail.HTTPStatus, seconds, detail.CredentialScoped}
			}
		}
		lease.downErr = hostRPC(lease.call, "host.stream.close", ref, nil)
	})
	return lease.downErr
}

func (lease *chatLease) reportCleanup(stage string, cleanupErr error) {
	request := struct {
		HostCallbackID string            `json:"host_callback_id"`
		Level          string            `json:"level"`
		Message        string            `json:"message"`
		Fields         map[string]string `json:"fields"`
	}{lease.callbackID, "error", "WorkBuddy stream cleanup failed", map[string]string{"stage": stage, "error": cleanupErr.Error()}}
	if err := hostRPC(lease.call, "host.log", request, nil); err != nil {
		// The host diagnostic channel failed too; stderr is the last available sink.
		log.Print("WorkBuddy stream diagnostic callback failed: ", err, "; cleanup: ", cleanupErr)
	}
}

func (lease *chatLease) read(ctx context.Context) ([]byte, bool, error) {
	if ctx.Err() != nil {
		return nil, true, failure("request_cancelled", "WorkBuddy request was cancelled or expired", 408)
	}
	var chunk struct {
		Payload []byte `json:"payload"`
		Error   string `json:"error"`
		Done    bool   `json:"done"`
	}
	if err := hostRPCContext(ctx, lease.call, "host.http.stream_read", streamReference{StreamID: lease.upstream}, &chunk); err != nil {
		return nil, true, err
	}
	if ctx.Err() != nil {
		return nil, true, failure("request_cancelled", "WorkBuddy request was cancelled or expired", 408)
	}
	if chunk.Error != "" {
		return nil, true, failure("upstream_stream_failed", "WorkBuddy response stream failed", 502)
	}
	return chunk.Payload, chunk.Done, nil
}

// settleChat keeps what a finished response proved. A 200 status alone proves
// nothing, because WorkBuddy can still refuse the request inside the stream.
func (s *Service) settleChat(req executorRequest, prepared preparedChat, err error) {
	if detail, ok := errors.AsType[*Error](err); ok {
		s.recordModelCooldown(req.AuthID, req.Model, detail)
	} else if err == nil && !prepared.messages {
		s.compatibility.remember(prepared.key, prepared.strategy)
	}
}

func (s *Service) execute(ctx context.Context, method string, raw []byte, call func(string, []byte) ([]byte, error)) (_ any, resultErr error) {
	if method == "executor.identifier" {
		var req struct{}
		if err := decode(raw, &req); err != nil {
			return nil, err
		}
		return map[string]string{"identifier": provider}, nil
	}
	if method == "executor.count_tokens" || method == "executor.http_request" {
		return nil, failure("unsupported_operation", "WorkBuddy does not provide token counting or arbitrary HTTP forwarding", 501)
	}
	var req executorRequest
	if err := decode(raw, &req); err != nil {
		return nil, err
	}
	streaming := method == "executor.execute_stream"
	if streaming && req.StreamID == "" {
		return nil, failure("invalid_request", "streaming execution requires a host stream ID", 400)
	}
	prepared, err := s.prepareChat(req, call)
	if err != nil {
		return nil, err
	}
	ctx, finish, err := s.begin(ctx, 1200*time.Second)
	if err != nil {
		return nil, err
	}
	if err := s.enforceCreditGuard(ctx, req, call, prepared); err != nil {
		finish()
		return nil, err
	}
	siteID := prepared.key.site
	if siteID == "" {
		siteID = "workbuddy"
	}
	factor, free := recordedCreditRate(prepared.catalog)
	sentAt, recorded, release := time.Now(), false, finish
	// Hold the service open until a failed request is counted.
	finish = func() {}
	defer func() {
		if recorded {
			return
		}
		if resultErr != nil {
			s.usage.record(UsageEvent{
				AuthIndex: req.AuthID, Site: siteID, Model: prepared.upstreamModel, Streaming: streaming,
				Status: "error", DurationMs: time.Since(sentAt).Milliseconds(),
				CreditFactor: factor, IsFree: free, Error: resultErr.Error(),
			})
		}
		release()
	}()
	signatureCorrected := false
	const maxChatAttempts = 4
	for range maxChatAttempts {
		var opened struct {
			StatusCode int                 `json:"status_code"`
			Headers    map[string][]string `json:"headers"`
			StreamID   string              `json:"stream_id"`
		}
		if err := hostRPCContext(ctx, call, "host.http.do_stream", prepared.request, &opened); err != nil {
			finish()
			return nil, err
		}
		if opened.StreamID == "" {
			finish()
			return nil, failure("host_callback_failed", "host returned no upstream stream ID", 502)
		}
		lease := &chatLease{call: call, upstream: opened.StreamID, callbackID: req.HostCallbackID}
		if streaming {
			lease.downstream = req.StreamID
		}
		cancelled := make(chan struct{})
		stopCancel := context.AfterFunc(ctx, func() {
			defer close(cancelled)
			cancelErr := failure("request_cancelled", "WorkBuddy request was cancelled or expired", 408)
			if err := lease.closeUpstream(); err != nil {
				lease.reportCleanup("upstream", err)
			}
			if err := lease.closeDownstream(cancelErr); err != nil {
				lease.reportCleanup("downstream", err)
			}
		})
		cleanup := func() error {
			upErr := lease.closeUpstream()
			if !stopCancel() {
				<-cancelled
			}
			return upErr
		}
		if opened.StatusCode < 200 || opened.StatusCode >= 300 {
			// Error contents stay bounded and private, including the first 401.
			var body []byte
			var readErr error
			for len(body) < chatErrorLimit {
				chunk, done, err := lease.read(ctx)
				if err != nil {
					readErr = err
					break
				}
				remaining := chatErrorLimit - len(body)
				if len(chunk) > remaining {
					chunk = chunk[:remaining]
				}
				body = append(body, chunk...)
				if done {
					break
				}
			}
			closeErr := cleanup()
			if readErr != nil {
				finish()
				if isRequestCancelled(readErr) {
					if closeErr != nil {
						lease.reportCleanup("upstream", closeErr)
					}
					return nil, requestCancelledFailure()
				}
				return nil, errors.Join(s.noteModelCooldown(req.AuthID, req.Model, chatHTTPFailure(opened.StatusCode, opened.Headers, body)), readErr, closeErr)
			}
			if closeErr != nil {
				lease.reportCleanup("upstream", closeErr)
			}
			if prepared.messages && !signatureCorrected && messagesSignatureRejected(body) {
				rewritten, changed, err := dropMessagesThinking(prepared.request.Body, true)
				if err != nil {
					finish()
					return nil, errors.Join(err, closeErr)
				}
				if changed {
					prepared.request.Body = rewritten
					signatureCorrected = true
					continue
				}
			}
			refused, afterTools := chatCorrectionSignals(opened.StatusCode, body)
			changed, err := prepared.correct(refused, afterTools)
			if err != nil {
				finish()
				return nil, errors.Join(err, closeErr)
			}
			if changed {
				if err := prepared.encodeBody(); err != nil {
					finish()
					return nil, errors.Join(err, closeErr)
				}
				continue
			}
			finish()
			return nil, errors.Join(s.noteModelCooldown(req.AuthID, req.Model, chatHTTPFailure(opened.StatusCode, opened.Headers, body)), closeErr)
		}
		if ctx.Err() != nil {
			closeErr := cleanup()
			finish()
			return nil, errors.Join(failure("request_cancelled", "WorkBuddy request was cancelled or expired", 408), closeErr)
		}
		prepared.body = nil
		prepared.request.Body = nil
		read := func() ([]byte, bool, error) { return lease.read(ctx) }
		startedAt := time.Now()
		recorded = true
		if !streaming {
			payload, parseErr := prepared.consume(read, nil)
			s.settleChat(req, prepared, parseErr)
			closeErr := cleanup()
			defer release()
			status := "success"
			var errText string
			var resultErr error
			if parseErr != nil || closeErr != nil {
				status = "error"
				if isRequestCancelled(parseErr) {
					resultErr = requestCancelledFailure()
				} else {
					resultErr = errors.Join(parseErr, closeErr)
				}
				errText = resultErr.Error()
			}
			tokUsage, _ := extractTokenUsageFromPayload(payload)
			estCredits := 0.0
			if status == "success" {
				estCredits = factor
			}
			s.usage.record(UsageEvent{
				AuthIndex:        req.AuthID,
				Site:             siteID,
				Model:            prepared.upstreamModel,
				Streaming:        false,
				Status:           status,
				DurationMs:       time.Since(startedAt).Milliseconds(),
				Usage:            tokUsage,
				CreditFactor:     factor,
				IsFree:           free,
				EstimatedCredits: estCredits,
				Error:            errText,
			})
			if resultErr != nil {
				return nil, resultErr
			}
			return ExecutorResponse{Payload: payload, Headers: map[string][]string{"Content-Type": {"application/json"}}}, nil
		}
		downstreamID := req.StreamID
		go func() {
			defer release()
			var streamUsage TokenUsage
			_, streamErr := prepared.consume(read, func(payload []byte) error {
				if ctx.Err() != nil {
					return failure("request_cancelled", "WorkBuddy request was cancelled or expired", 408)
				}
				if u, ok := extractTokenUsageFromPayload(payload); ok {
					streamUsage = mergeTokenUsage(streamUsage, u)
				}
				return hostRPCContext(ctx, call, "host.stream.emit", struct {
					StreamID string `json:"stream_id"`
					Payload  []byte `json:"payload"`
				}{downstreamID, payload}, nil)
			})
			s.settleChat(req, prepared, streamErr)
			status := "success"
			var errText string
			estCredits := factor
			if streamErr != nil {
				status = "error"
				errText = streamErr.Error()
				estCredits = 0
			}
			s.usage.record(UsageEvent{
				AuthIndex:        req.AuthID,
				Site:             siteID,
				Model:            prepared.upstreamModel,
				Streaming:        true,
				Status:           status,
				DurationMs:       time.Since(startedAt).Milliseconds(),
				Usage:            streamUsage,
				CreditFactor:     factor,
				IsFree:           free,
				EstimatedCredits: estCredits,
				Error:            errText,
			})
			if closeErr := lease.closeDownstream(streamErr); closeErr != nil {
				lease.reportCleanup("downstream", closeErr)
			}
			if closeErr := cleanup(); closeErr != nil {
				lease.reportCleanup("upstream", closeErr)
			}
		}()
		return executorStreamResponse{Headers: map[string][]string{"Content-Type": {"text/event-stream"}}}, nil
	}
	finish()
	return nil, failure("recovery_limit_exceeded", "WorkBuddy request exhausted its bounded recovery attempts", 502)
}
