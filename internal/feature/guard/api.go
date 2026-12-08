package guard

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/INKCR0W/yabot/internal/platform/dispatch"
	"github.com/INKCR0W/yabot/internal/platform/miniapp/api"
	"github.com/INKCR0W/yabot/internal/verifier"
)

const (
	openMaxAge      = time.Hour
	authLeeway      = time.Minute
	payloadLimit    = 16 << 10
	reportCodeLimit = 64
	apiWait         = 13 * time.Second
)

type guardRoutes []api.Route

func (r guardRoutes) Routes() []api.Route { return r }

func (g *Guard) mountAPI() {
	g.deps.API.Mount(guardRoutes{
		{Method: http.MethodPost, Path: "/guard/open", Handler: g.apiHandler(eventOpen)},
		{Method: http.MethodPost, Path: "/guard/submit", Handler: g.apiHandler(eventSubmit)},
		{Method: http.MethodPost, Path: "/guard/report", Handler: g.apiHandler(eventReport)},
	})
}

type submitBody struct {
	Attempt *int            `json:"attempt"`
	Payload json.RawMessage `json:"payload"`
}

type reportBody struct {
	Attempt *int   `json:"attempt"`
	Code    string `json:"code"`
	Phase   string `json:"phase"`
}

type apiCall struct {
	authDate time.Time
	report   reportBody
	response chan apiResponse
	grant    chan checkGrant
	answered bool
}

type apiResponse struct {
	status int
	code   string
	body   any
}

type resultBody struct {
	Result  string `json:"result"`
	Attempt int    `json:"attempt,omitempty"`
}

type openBody struct {
	State    State   `json:"state"`
	Result   *string `json:"result"`
	Language string  `json:"language"`
	Chat     struct {
		Title string `json:"title"`
	} `json:"chat"`
	RemainingSec int64          `json:"remaining_sec"`
	Attempt      int            `json:"attempt"`
	MaxAttempts  int            `json:"max_attempts"`
	Challenge    *challengeBody `json:"challenge,omitempty"`
}

type challengeBody struct {
	Kind   string          `json:"kind"`
	Public json.RawMessage `json:"public"`
}

func (g *Guard) apiHandler(kind eventKind) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, _ := api.IdentityFrom(r.Context())
		s := Session{Chat: id.ChatID, User: id.UserID, QueryID: id.JoinQueryID}
		switch {
		case s.Chat == 0 || s.QueryID == "":
			g.observe(s, "not_found", slog.LevelInfo)
			g.writeAPI(w, r, apiResponse{status: http.StatusNotFound, code: api.CodeNotFound})
			return
		case kind == eventOpen && g.deps.Now().Sub(id.AuthDate) > openMaxAge:
			g.observe(s, "open_auth_expired", slog.LevelInfo)
			g.writeAPI(w, r, apiResponse{status: http.StatusUnauthorized, code: api.CodeUnauthorized})
			return
		}

		call := &apiCall{authDate: id.AuthDate, response: make(chan apiResponse, 1)}
		work := &eventWork{source: s, event: event{Kind: kind, QueryID: s.QueryID}, api: call}
		ctx, cancel := context.WithTimeout(r.Context(), apiWait)
		defer cancel()
		switch kind {
		case eventOpen:
			var body *struct{}
			if api.DecodeJSON(r, &body) != nil || body == nil {
				g.writeAPI(w, r, apiResponse{status: http.StatusBadRequest, code: api.CodeBadRequest})
				return
			}
			g.dispatchAPI(work)
		case eventReport:
			b := &call.report
			if api.DecodeJSON(r, b) != nil || b.Attempt == nil || !validReportCode(b.Code) || (b.Phase != "load" && b.Phase != "challenge") {
				g.writeAPI(w, r, apiResponse{status: http.StatusBadRequest, code: api.CodeBadRequest})
				return
			}
			work.event.Attempt = *b.Attempt
			g.dispatchAPI(work)
		case eventSubmit:
			var b submitBody
			if api.DecodeJSON(r, &b) != nil || b.Attempt == nil || len(b.Payload) == 0 || len(b.Payload) > payloadLimit {
				g.writeAPI(w, r, apiResponse{status: http.StatusBadRequest, code: api.CodeBadRequest})
				return
			}
			work.event.Attempt = *b.Attempt
			call.grant = make(chan checkGrant, 1)
			go g.submit(context.WithoutCancel(r.Context()), work, b.Payload)
		}
		select {
		case response := <-call.response:
			g.writeAPI(w, r, response)
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				g.observe(s, "api_timeout", slog.LevelInfo)
				g.writeAPI(w, r, busyResponse())
			} else {
				g.observe(s, "api_disconnected", slog.LevelInfo)
			}
		}
	})
}

func (g *Guard) dispatchAPI(w *eventWork) {
	source, call := w.source, w.api
	k := keyOf(source.Chat, source.User)
	err := g.deps.Dispatcher.Submit(k, func(_ context.Context, sh *dispatch.Shard) {
		if !sh.Defer(k, g.item(w)) {
			g.observe(source, "mailbox_full", slog.LevelInfo)
			call.finish(busyResponse())
		}
	})
	if err != nil {
		reason := "inbox_full"
		if errors.Is(err, dispatch.ErrClosed) {
			reason = "shutdown"
		}
		g.observe(source, reason, slog.LevelInfo)
		call.finish(busyResponse())
	}
}

func (c *apiCall) finish(response apiResponse) {
	if c.answered {
		return
	}
	c.answered = true
	if c.grant != nil {
		close(c.grant)
	}
	select {
	case c.response <- response:
	default:
	}
}

func busyResponse() apiResponse {
	return apiResponse{status: http.StatusServiceUnavailable, code: api.CodeBusy}
}

func (g *Guard) writeAPI(w http.ResponseWriter, r *http.Request, response apiResponse) {
	if response.code != "" {
		g.metrics.labeled("yabot_guard_api_errors_total", "code", response.code)
		g.deps.API.Error(w, r, response.status, response.code)
		return
	}
	g.deps.API.WriteJSON(w, response.status, response.body)
}

func (g *Guard) prepareAPI(sh *dispatch.Shard, k dispatch.Key, local *shardState, w *eventWork, s Session, now time.Time) (Session, bool) {
	active := s.QueryID == w.source.QueryID
	if !active {
		if recent, ok := local.recent.get(k, now); ok && recent.Result != "" && recent.QueryHash == hashQuery(w.source.QueryID) {
			s = w.source
			s.State, s.Result, s.UpdateID = StateClosed, recent.Result, recent.Order.ID
		}
	} else if w.event.Kind == eventOpen && w.api.authDate.Before(time.Unix(s.ReqDate, 0).Add(-authLeeway)) {
		g.observe(s, "open_auth_expired", slog.LevelInfo)
		w.api.finish(apiResponse{status: http.StatusUnauthorized, code: api.CodeUnauthorized})
		return s, false
	}

	if s.QueryID == w.source.QueryID {
		w.source = s
	}
	if w.event.Kind == eventReport {
		code := reportCodeGroup(w.api.report.Code)
		g.metrics.labeled("yabot_turnstile_client_errors_total", "code", code)
		if code != "other" {
			code = w.api.report.Code
		}
		g.log(w.source, "guard challenge reported by client", slog.LevelInfo, "code", code, "phase", w.api.report.Phase)
	}
	if w.event.Kind == eventSubmit && active {
		ticket, ok := sh.Admit()
		if !ok {
			g.observe(s, "reserve_admission", slog.LevelInfo)
			w.api.finish(busyResponse())
			return s, false
		}
		w.ticket = &ticket
	}
	return s, true
}

func validReportCode(code string) bool {
	if len(code) == 0 || len(code) > reportCodeLimit {
		return false
	}
	for _, c := range code {
		if !(c >= '0' && c <= '9' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

func reportCodeGroup(code string) string {
	if len(code) == 6 {
		if _, err := strconv.ParseUint(code, 10, 32); err == nil {
			return code[:3]
		}
	}
	return "other"
}

func (g *Guard) openResponse(w *eventWork, reply replyEffect) apiResponse {
	s := w.source
	body := openBody{
		State: reply.State, Attempt: reply.Attempt, MaxAttempts: w.settings.MaxAttempts,
		Language: g.deps.UserLanguage(s.User),
	}
	if snap, ok := g.deps.Chats.State(s.Chat); ok {
		body.Chat.Title = snap.Title
	}
	if reply.Result != "" {
		body.Result = &reply.Result
	}
	if left := reply.Deadline.Sub(g.deps.Now()); left > 0 {
		body.RemainingSec = int64((left-1)/time.Second) + 1
	}
	if reply.State == StatePresented || reply.State == StateVerifying {
		body.Challenge = g.beginChallenge(s, w.settings.Verifier)
		if body.Challenge == nil {
			g.observe(s, "challenge_failed", slog.LevelError)
			return apiResponse{status: http.StatusInternalServerError, code: api.CodeInternal}
		}
	}
	return apiResponse{status: http.StatusOK, body: body}
}

func (g *Guard) beginChallenge(s Session, kind string) *challengeBody {
	v, ok := g.deps.Verifiers.Get(kind)
	if !ok {
		return nil
	}
	challenge, err := v.Begin(context.Background(), verifier.BeginInput{ChatID: s.Chat, UserID: s.User, QueryID: s.QueryID})
	if err != nil {
		return nil
	}
	return &challengeBody{Kind: challenge.Kind, Public: challenge.Public}
}
