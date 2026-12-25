package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/VictoriaMetrics/metrics"

	"github.com/a0love/yabot/internal/feature/ads"
	"github.com/a0love/yabot/internal/feature/guard"
	"github.com/a0love/yabot/internal/platform/config"
	"github.com/a0love/yabot/internal/platform/httpx"
	"github.com/a0love/yabot/internal/platform/janitor"
	"github.com/a0love/yabot/internal/platform/obs"
	"github.com/a0love/yabot/internal/platform/release"
	"github.com/a0love/yabot/internal/platform/store"
	"github.com/a0love/yabot/internal/platform/store/storetest"
	"github.com/a0love/yabot/internal/platform/telegram"
	"github.com/a0love/yabot/internal/tenant/chats"
	"github.com/a0love/yabot/internal/tenant/erasure"
	"github.com/a0love/yabot/internal/tenant/prefs"
	"github.com/a0love/yabot/internal/tenant/settings"
)

func TestAssembledUserErasure(t *testing.T) {
	const userID, chatID = 42, -101
	db, view, server, token := startErasureService(t)
	ctx := t.Context()
	// A claim verified across the deletion must not restore the owner.
	claim, err := view.ClaimToken(userID, chatID)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+"/api/v1/me/delete", strings.NewReader(`{"confirm":true}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", erasureAuthorization(token, userID))
	resp, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	if err := errors.Join(err, resp.Body.Close()); err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("delete returned %s: %s", resp.Status, body)
	}

	for _, tc := range []struct {
		query string
		want  int
	}{
		{"SELECT count(*) FROM guard_sessions", 0},
		{"SELECT count(*) FROM guard_history", 0},
		{"SELECT count(*) FROM chats WHERE owner_id IS NULL", 1},
		{"SELECT count(*) FROM chat_settings WHERE updated_by IS NULL", 1},
		{"SELECT count(*) FROM settings_audit WHERE actor IS NULL", 1},
		{"SELECT count(*) FROM user_prefs", 0},
		{"SELECT count(*) FROM peer_lists WHERE chat_id=-102 AND list='blacklist' AND peer_id=42", 1},
		{"SELECT count(*) FROM peer_lists WHERE list='managers' AND peer_id=42", 1},
		{"SELECT count(*) FROM peer_lists WHERE list='admins'", 0},
		{"SELECT count(*) FROM ad_records", 0},
		{"SELECT count(*) FROM ad_exempt", 0},
	} {
		var got int
		if err := db.Read().QueryRowContext(ctx, tc.query).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != tc.want {
			t.Errorf("%s = %d, want %d", tc.query, got, tc.want)
		}
	}
	if err := view.SetOwner(ctx, chatID, userID, claim); !errors.Is(err, chats.ErrBusy) {
		t.Errorf("pre-erasure claim returned %v, want ErrBusy", err)
	}
	if chat, ok := view.State(chatID); !ok || chat.OwnerID != 0 {
		t.Errorf("owner after stale claim = %d, chat found = %t", chat.OwnerID, ok)
	}
}

func startErasureService(t *testing.T) (*store.Store, *chats.Chats, *httptest.Server, string) {
	t.Helper()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/getMe") {
			t.Errorf("unexpected Telegram method: %s", r.URL.Path)
		}
		if _, err := io.WriteString(w, `{"ok":true,"result":{"id":123456,"username":"test_bot","supports_join_request_queries":true}}`); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(upstream.Close)
	cfg, err := config.Parse([]byte(fmt.Sprintf(`
        telegram.token = "123456:fake"
        telegram.api_server = %q
        store.dir = %q
        turnstile.site_key = "test"
        turnstile.secret = "test"
        security.hmac_key = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="
    `, upstream.URL, storetest.TempDir(t))), nil)
	if err != nil {
		t.Fatal(err)
	}
	token := cfg.Telegram.Token.Reveal()
	skew := telegram.NewTimeSkew(nil, nil)
	client, err := telegram.New(telegram.Config{Token: token, ServerURL: cfg.Telegram.APIServer, Skew: skew})
	if err != nil {
		t.Fatal(err)
	}
	me, err := getMe(t.Context(), client)
	if err != nil {
		t.Fatal(err)
	}
	components, err := assemble(t.Context(), assembly{
		cfg: cfg, log: slog.New(slog.DiscardHandler), metrics: metrics.NewSet(), health: obs.NewHealth(),
		fatal: func(name string, err error) { t.Errorf("%s: %v", name, err) }, client: client, skew: skew, me: me,
		releases: release.New(release.Deps{}), switcher: &switcher{},
	})
	if err != nil {
		t.Fatal(err)
	}
	var db *store.Store
	var view *chats.Chats
	var registry *settings.Registry
	var preferences *prefs.Prefs
	var messages *ads.Ads
	var applications *guard.Guard
	for _, component := range components {
		switch c := component.(type) {
		case *obs.Admin, *janitor.Janitor:
			continue
		case *httpx.Server:
			// Compare pointers because sequential writes cannot expose separate gates after erasure.
			gate := erasureGatePointer(t, view, "erasure")
			if erasureGatePointer(t, registry, "erasure") != gate {
				t.Fatal("settings and chats use different erasure gates")
			}
			if erasureGatePointer(t, preferences, "deps", "Erasure") != gate {
				t.Fatal("prefs and chats use different erasure gates")
			}
			if erasureGatePointer(t, messages, "deps", "Erasure") != gate {
				t.Fatal("ads and chats use different erasure gates")
			}
			if erasureGatePointer(t, applications, "deps", "Erasure") != gate {
				t.Fatal("guard and chats use different erasure gates")
			}
			server := httptest.NewServer(c.Handler())
			t.Cleanup(server.Close)
			return db, view, server, token
		case *chats.Chats:
			view = c
		case *settings.Registry:
			registry = c
		case *prefs.Prefs:
			preferences = c
		case *ads.Ads:
			messages = c
		case *guard.Guard:
			applications = c
		}
		if err := component.Start(t.Context()); err != nil {
			t.Fatalf("start %s: %v", component.Name(), err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := component.Stop(ctx); err != nil {
				t.Errorf("stop %s: %v", component.Name(), err)
			}
		})
		if s, ok := component.(*store.Store); ok {
			db = s
			if err := db.WriteWait(t.Context(), seedErasureData); err != nil {
				t.Fatal(err)
			}
		}
	}
	t.Fatal("missing HTTP server")
	return nil, nil, nil, ""
}

func erasureGatePointer(t *testing.T, component any, fields ...string) uintptr {
	t.Helper()
	v := reflect.ValueOf(component).Elem()
	for _, field := range fields {
		if v.Kind() != reflect.Struct {
			t.Fatalf("cannot read %T.%s", component, strings.Join(fields, "."))
		}
		v = v.FieldByName(field)
	}
	if !v.IsValid() || v.Type() != reflect.TypeFor[*erasure.Gate]() || v.IsNil() {
		t.Fatalf("expected a non-nil erasure gate at %T.%s", component, strings.Join(fields, "."))
	}
	return v.Pointer()
}

func seedErasureData(tx *sql.Tx) error {
	// Observe the other identities at the first guard cleanup without relying on clock resolution.
	_, err := tx.Exec(`
        INSERT INTO chats(chat_id,type,state,owner_id,updated_at) VALUES(-101,'supergroup','active',42,1);
        INSERT INTO chat_settings(chat_id,feature,version,rev,data,etag,updated_by,updated_at)
            VALUES(-101,'commands',1,1,'{"enabled":true,"access":"admins"}','"1"',42,1);
        INSERT INTO settings_audit(chat_id,feature,actor,diff,created_at) VALUES(-101,'commands',42,'{}',1);
        INSERT INTO user_prefs(user_id,language) VALUES(42,'en');
        -- Another chat's blacklist: this chat's would decline the recovered application.
        INSERT INTO peer_lists(list,chat_id,peer_id,added_at) VALUES('blacklist',-102,42,1),('managers',-102,42,1),('admins',-102,42,1);
        INSERT INTO guard_sessions(chat_id,user_id,query_id,state,attempts,opened,req_date,update_id,
            recv_at,present_by,deadline,decision,reason,p0_ambiguous,seq,mode,user_chat_id)
            VALUES(-101,42,'pm_test','presented',0,0,2,2,2000,3000,(unixepoch()+300)*1000,'','',0,1,'private',42);
        INSERT INTO guard_history(chat_id,user_id,query_hash,req_date,update_id,result,reason,recv_at,closed_at)
            VALUES(-101,42,zeroblob(16),1,1,'approved','verified',1000,1500);
        INSERT INTO ad_records(chat_id,user_id,message_id,sent_at,name,username,text,kind,source,message_state,member_state)
            VALUES(-101,42,1,unixepoch(),'','','text','ad','model','kept','none');
        INSERT INTO ad_exempt(chat_id,user_id) VALUES(-101,42);
        CREATE TRIGGER guard_first BEFORE DELETE ON guard_history
        WHEN NOT EXISTS (SELECT 1 FROM chats WHERE owner_id=OLD.user_id)
          OR NOT EXISTS (SELECT 1 FROM chat_settings WHERE updated_by=OLD.user_id)
          OR NOT EXISTS (SELECT 1 FROM user_prefs WHERE user_id=OLD.user_id)
        BEGIN SELECT RAISE(ABORT,'guard must erase first'); END;`)
	return err
}

func erasureAuthorization(token string, userID int64) string {
	date := strconv.FormatInt(time.Now().Unix(), 10)
	user := fmt.Sprintf(`{"id":%d}`, userID)
	secret := hmac.New(sha256.New, []byte("WebAppData"))
	secret.Write([]byte(token))
	mac := hmac.New(sha256.New, secret.Sum(nil))
	fmt.Fprintf(mac, "auth_date=%s\nuser=%s", date, user)
	return "tma " + url.Values{"auth_date": {date}, "user": {user}, "hash": {hex.EncodeToString(mac.Sum(nil))}}.Encode()
}
