package httpapi

import (
	"context"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/movieclaw/movieclaw/server/internal/i18n"
)

const pushAlertTTL = 24 * time.Hour

var pushDefaultRetryDelays = []time.Duration{30 * time.Second, 120 * time.Second}

type pushOutgoing struct {
	DeviceID       int64
	DeviceName     string
	Topic          string
	Message        map[string]any
	ExpiresAt      int64
	FailedChannels map[string]bool
}

func (o *pushOutgoing) token() string {
	if o == nil || o.Message == nil {
		return ""
	}
	token, _ := o.Message["token"].(string)
	return strings.ToLower(token)
}

type pushOutcome struct {
	DeviceID      int64
	DeviceName    string
	Result        string
	Message       string
	MessageKey    string
	MessageParams map[string]any
	ChannelID     string
}

func (o pushOutcome) rendered(locale string) string {
	if o.MessageKey != "" {
		return i18n.T(locale, o.MessageKey, o.MessageParams)
	}
	if o.Message != "" {
		return o.Message
	}
	if o.Result == "ok" {
		return i18n.T(locale, "push.outcome.delivered", nil)
	}
	return ""
}

func pushBuildMessage(token, topic, environment, payload, collapseID, level string, relevance *float64) map[string]any {
	if level == "" {
		level = "active"
	}
	now := time.Now().UTC()
	message := map[string]any{
		"id":          pushRandomUUID(),
		"platform":    "apns",
		"token":       token,
		"topic":       topic,
		"environment": environment,
		"type":        "alert",
		"priority":    10,
		"expires_at":  now.Add(pushAlertTTL).Unix(),
		"payload":     payload,
	}
	aps := map[string]any{}
	if level != "passive" {
		aps["sound"] = "default"
	}
	if level != "active" {
		aps["interruption-level"] = level
	}
	if relevance != nil {
		v := math.Round(math.Max(0, math.Min(1, *relevance))*100) / 100
		aps["relevance-score"] = v
	}
	if len(aps) > 0 {
		message["aps"] = aps
	}
	if collapseID != "" {
		message["collapse_id"] = collapseID
	}
	return message
}

type pushRetryBatch struct {
	due     time.Time
	attempt int
	items   []*pushOutgoing
}

type pushDispatcher struct {
	app         *App
	mu          sync.Mutex
	retryDelays []time.Duration
	queue       []pushRetryBatch
	wake        chan struct{}
	started     bool
}

func newPushDispatcher(app *App) *pushDispatcher {
	return &pushDispatcher{
		app:         app,
		retryDelays: append([]time.Duration(nil), pushDefaultRetryDelays...),
		wake:        make(chan struct{}, 1),
	}
}

func (d *pushDispatcher) setRetryDelays(delays []time.Duration) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.retryDelays = append([]time.Duration(nil), delays...)
}

func (d *pushDispatcher) retryDelay(attempt int) (time.Duration, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if attempt < 0 || attempt >= len(d.retryDelays) {
		return 0, false
	}
	return d.retryDelays[attempt], true
}

func (d *pushDispatcher) start() {
	if d == nil || d.started {
		return
	}
	d.started = true
	d.app.bgWG.Add(1)
	go d.loop()
}

func (d *pushDispatcher) signal() {
	select {
	case d.wake <- struct{}{}:
	default:
	}
}

func (d *pushDispatcher) schedule(items []*pushOutgoing, attempt int) bool {
	delay, ok := d.retryDelay(attempt)
	if !ok || len(items) == 0 {
		return false
	}
	if d.app.closeCtx.Err() != nil {
		return false
	}
	batch := pushRetryBatch{due: time.Now().Add(delay), attempt: attempt, items: items}
	d.mu.Lock()
	d.queue = append(d.queue, batch)
	d.mu.Unlock()
	d.signal()
	return true
}

func (d *pushDispatcher) takeDue(now time.Time) []pushRetryBatch {
	d.mu.Lock()
	defer d.mu.Unlock()
	var due []pushRetryBatch
	kept := d.queue[:0]
	for _, batch := range d.queue {
		if !batch.due.After(now) {
			due = append(due, batch)
		} else {
			kept = append(kept, batch)
		}
	}
	d.queue = kept
	return due
}

func (d *pushDispatcher) nextDue() (time.Time, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.queue) == 0 {
		return time.Time{}, false
	}
	earliest := d.queue[0].due
	for _, batch := range d.queue[1:] {
		if batch.due.Before(earliest) {
			earliest = batch.due
		}
	}
	return earliest, true
}

func (d *pushDispatcher) loop() {
	defer d.app.bgWG.Done()
	for {
		due, ok := d.nextDue()
		if !ok {
			select {
			case <-d.app.closeCtx.Done():
				return
			case <-d.wake:
				continue
			}
		}
		wait := time.Until(due)
		if wait > 0 {
			timer := time.NewTimer(wait)
			select {
			case <-d.app.closeCtx.Done():
				timer.Stop()
				return
			case <-d.wake:
				timer.Stop()
				continue
			case <-timer.C:
			}
		}
		batches := d.takeDue(time.Now())
		for _, batch := range batches {
			batch := batch
			d.app.bgWG.Add(1)
			go func() {
				defer d.app.bgWG.Done()
				d.runRetry(batch)
			}()
		}
	}
}

func (d *pushDispatcher) runRetry(batch pushRetryBatch) {
	now := time.Now().Unix()
	alive := make([]*pushOutgoing, 0, len(batch.items))
	for _, item := range batch.items {
		if item.ExpiresAt > now {
			alive = append(alive, item)
		}
	}
	if len(alive) == 0 {
		return
	}
	_, _ = d.app.pushDeliver(d.app.closeCtx, alive, batch.attempt+1)
}

func pushRelayErrorRetryable(e *pushRelayCallError) bool {
	if e == nil {
		return false
	}
	if e.Network {
		return true
	}
	switch e.Key {
	case "push.relay.notJson", "push.relay.mismatch", "push.relay.unauthorized",
		"push.relay.forbidden", "push.relay.unavailable":
		return true
	}
	return false
}

func (a *App) pushDeliver(ctx context.Context, items []*pushOutgoing, attempt int) ([]pushOutcome, error) {
	if len(items) == 0 {
		return nil, nil
	}
	channels, _, err := a.loadPushChannelList(ctx, "zh-Hans")
	if err != nil {
		return nil, err
	}
	byID := make(map[string]pushChannel, len(channels))
	for _, c := range channels {
		byID[c.ID] = c
	}
	outcomes := []pushOutcome{}
	retryItems := []*pushOutgoing{}
	pending := items
	for len(pending) > 0 {
		groups := map[string][]*pushOutgoing{}
		groupOrder := []string{}
		nextPending := []*pushOutgoing{}
		for _, item := range pending {
			candidates := []pushChannel{}
			for _, c := range pushRouteChannels(channels, item.Topic, "alert") {
				if !item.FailedChannels[c.ID] {
					candidates = append(candidates, c)
				}
			}
			if len(candidates) == 0 {
				if len(item.FailedChannels) > 0 {
					retryItems = append(retryItems, item)
				} else {
					outcomes = append(outcomes, pushOutcome{
						DeviceID: item.DeviceID, DeviceName: item.DeviceName,
						Result: "no_channel", MessageKey: "push.outcome.noChannel",
					})
				}
				continue
			}
			available := []pushChannel{}
			for _, c := range candidates {
				rt := pushRuntimeFor(c.ID)
				if rt.blocked() {
					continue
				}
				if blocked, _, _, _ := rt.deviceBlock(item.token()); blocked {
					continue
				}
				available = append(available, c)
			}
			if len(available) == 0 {
				outcomes = append(outcomes, pushBlockedOutcome(item, candidates[0]))
				continue
			}
			channel := available[0]
			if _, ok := groups[channel.ID]; !ok {
				groupOrder = append(groupOrder, channel.ID)
			}
			groups[channel.ID] = append(groups[channel.ID], item)
		}
		pending = nextPending
		for _, cid := range groupOrder {
			channel := byID[cid]
			group := groups[cid]
			maxBatch := channel.maxBatch()
			for start := 0; start < len(group); start += maxBatch {
				end := start + maxBatch
				if end > len(group) {
					end = len(group)
				}
				batch := group[start:end]
				sent, batchFailed := a.pushSendBatch(ctx, channel, batch)
				if batchFailed {
					for _, item := range batch {
						if item.FailedChannels == nil {
							item.FailedChannels = map[string]bool{}
						}
						item.FailedChannels[channel.ID] = true
					}
					pending = append(pending, batch...)
					continue
				}
				for i, outcome := range sent {
					outcomes = append(outcomes, outcome)
					if outcome.Result == "retry" && i < len(batch) {
						retryItems = append(retryItems, batch[i])
					}
				}
			}
		}
	}
	final := make([]pushOutcome, 0, len(outcomes))
	for _, o := range outcomes {
		if o.Result != "retry" {
			final = append(final, o)
		}
	}
	if len(retryItems) > 0 {
		if a.pushDispatcher != nil {
			if _, ok := a.pushDispatcher.retryDelay(attempt); ok {
				for _, item := range retryItems {
					item.FailedChannels = map[string]bool{}
				}
				if a.pushDispatcher.schedule(retryItems, attempt) {
					for _, item := range retryItems {
						final = append(final, pushOutcome{
							DeviceID: item.DeviceID, DeviceName: item.DeviceName,
							Result: "queued", MessageKey: "push.outcome.queued",
						})
					}
					return final, nil
				}
			}
		}
		for _, item := range retryItems {
			final = append(final, pushOutcome{
				DeviceID: item.DeviceID, DeviceName: item.DeviceName,
				Result: "failed", MessageKey: "push.outcome.failed",
			})
		}
	}
	return final, nil
}

func pushBlockedOutcome(item *pushOutgoing, channel pushChannel) pushOutcome {
	rt := pushRuntimeFor(channel.ID)
	blocked, msg, key, params := rt.blockedState()
	if !blocked {
		blocked, msg, key, params = rt.deviceBlock(item.token())
	}
	if !blocked {
		msg, key, params = "", "push.channels.quotaExhausted", nil
	}
	return pushOutcome{
		DeviceID: item.DeviceID, DeviceName: item.DeviceName,
		Result: "rate_limited", Message: msg, MessageKey: key, MessageParams: params,
		ChannelID: channel.ID,
	}
}

func (a *App) pushSendBatch(ctx context.Context, channel pushChannel, batch []*pushOutgoing) ([]pushOutcome, bool) {
	messages := make([]map[string]any, 0, len(batch))
	for _, item := range batch {
		messages = append(messages, item.Message)
	}
	var resp *pushRelayResponse
	var callErr *pushRelayCallError
	for _, u := range channel.URLs {
		resp, callErr = pushPostRelay(ctx, u, channel.Bearer, messages, "zh-Hans")
		if callErr == nil {
			break
		}
		if !pushRelayErrorRetryable(callErr) {
			break
		}
	}
	if resp == nil {
		if callErr == nil {
			callErr = &pushRelayCallError{Key: "push.relay.noAddresses"}
		}
		pushRuntimeFor(channel.ID).recordFailure(pushRelayErrorText("zh-Hans", callErr), callErr.Network)
		if pushRelayErrorRetryable(callErr) {
			return nil, true
		}
		out := make([]pushOutcome, 0, len(batch))
		for _, item := range batch {
			out = append(out, pushOutcome{
				DeviceID: item.DeviceID, DeviceName: item.DeviceName, Result: "failed",
				MessageKey: callErr.Key, MessageParams: callErr.Params, ChannelID: channel.ID,
			})
		}
		return out, false
	}
	pushRuntimeFor(channel.ID).recordSuccess(resp.Quota)
	out := make([]pushOutcome, 0, len(batch))
	for i, item := range batch {
		result := map[string]any{}
		if i < len(resp.Results) {
			result = resp.Results[i]
		}
		out = append(out, a.pushHandleResult(ctx, channel, item, result))
	}
	return out, false
}

func (a *App) pushHandleResult(ctx context.Context, channel pushChannel, item *pushOutgoing, result map[string]any) pushOutcome {
	code, _ := result["result"].(string)
	message, _ := result["message"].(string)
	out := pushOutcome{
		DeviceID: item.DeviceID, DeviceName: item.DeviceName,
		Result: code, Message: message, ChannelID: channel.ID,
	}
	if out.Result == "" {
		out.Result = "failed"
	}
	if code == "ok" || code == "" {
		return out
	}
	token := item.token()
	switch code {
	case "unregistered":
		_, _ = a.DB.SQL.ExecContext(ctx, `UPDATE login_device SET push_token = NULL, push_topic = NULL,
			push_environment = NULL, push_types = NULL, push_key_id = NULL, push_key = NULL, push_problem = NULL
			WHERE id = ? AND push_token = ?`, item.DeviceID, token)
	case "bad_token":
		_, _ = a.DB.SQL.ExecContext(ctx, `UPDATE login_device SET push_problem = 'bad_token' WHERE id = ? AND push_token = ?`,
			item.DeviceID, token)
	case "rate_limited":
		retryAfter := int64(3600)
		if n, ok := decodeJSONNumberInt(result["retry_after"]); ok && n > 0 {
			retryAfter = n
		}
		until := time.Now().UTC().Add(time.Duration(retryAfter) * time.Second)
		limit, _ := result["limit"].(string)
		reason, _ := result["reason"].(string)
		dim := limit
		if dim == "" {
			dim = reason
		}
		rt := pushRuntimeFor(channel.ID)
		if dim == "day" {
			key := ""
			if message == "" {
				key = "push.channels.quotaExhausted"
			}
			rt.blockChannel(until, message, key, nil)
		} else {
			key := ""
			if message == "" {
				key = "push.outcome.deviceQuota"
			}
			rt.blockDevice(token, until, message, key, nil)
		}
	case "apns_error":
		if retryable, _ := result["retryable"].(bool); retryable {
			out.Result = "retry"
		}
	case "topic_not_allowed":
		msg := message
		if msg == "" {
			msg = i18n.T("zh-Hans", "push.channels.topicNotAllowed", nil)
		}
		pushRuntimeFor(channel.ID).recordFailure(msg, false)
	}
	return out
}
