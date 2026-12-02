package commands

import (
	"encoding/json"
	"io"
	"net/http"
	"path"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"github.com/INKCR0W/yabot/internal/platform/i18n"
)

func TestSyncMenuRequests(t *testing.T) {
	for _, tc := range []struct {
		name    string
		method  string
		enabled bool
	}{
		{name: "set menus", method: "setMyCommands", enabled: true},
		{name: "delete menus", method: "deleteMyCommands"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := map[menuDestination][]string{
				{scope: "all_private_chats"}:                       {"start"},
				{scope: "all_private_chats", language: "zh"}:       {"start"},
				{scope: "all_chat_administrators"}:                 {"ban", "unban"},
				{scope: "all_chat_administrators", language: "zh"}: {"ban", "unban"},
			}
			upstream := newMenuTestBot(t, func(req *http.Request) string {
				if req.Method != http.MethodPost || path.Base(req.URL.Path) != tc.method {
					t.Fatalf("request = %s %s, want POST %s", req.Method, path.Base(req.URL.Path), tc.method)
				}
				destination := readMenuDestination(t, req)
				wantCommands, found := want[destination]
				if !found {
					t.Fatalf("unexpected or repeated menu destination: %+v", destination)
				}
				delete(want, destination)

				commandsForm := req.MultipartForm.Value["commands"]
				if !tc.enabled {
					if len(commandsForm) != 0 {
						t.Fatalf("delete menu included commands: %v", commandsForm)
					}
					return `{"ok":true,"result":true}`
				}
				if len(commandsForm) != 1 {
					t.Fatalf("expected one commands field, got %v", commandsForm)
				}
				var commands []models.BotCommand
				if err := json.Unmarshal([]byte(commandsForm[0]), &commands); err != nil {
					t.Fatalf("decode commands: %v", err)
				}
				names := make([]string, 0, len(commands))
				for _, command := range commands {
					names = append(names, command.Command)
					isChinese := strings.ContainsFunc(command.Description, func(r rune) bool {
						return unicode.Is(unicode.Han, r)
					})
					if strings.TrimSpace(command.Description) == "" || isChinese != (destination.language == "zh") {
						t.Errorf("%s %s description %q has the wrong language", destination.language, command.Command, command.Description)
					}
				}
				if !slices.Equal(names, wantCommands) {
					t.Errorf("commands = %v, want %v", names, wantCommands)
				}
				return `{"ok":true,"result":true}`
			})
			if err := SyncMenu(t.Context(), upstream, newMenuTestCatalog(t), tc.enabled); err != nil {
				t.Fatalf("sync menu: %v", err)
			}
			if len(want) != 0 {
				t.Errorf("missing menu requests: %v", want)
			}
		})
	}
}

func TestSyncMenuReportsAllFailuresWithoutToken(t *testing.T) {
	attempts := 0
	upstream := newMenuTestBot(t, func(req *http.Request) string {
		attempts++
		switch readMenuDestination(t, req) {
		case menuDestination{scope: "all_private_chats"}:
			return `{"ok":false,"error_code":403,"description":"permission denied for ` + menuTestToken + `"}`
		case menuDestination{scope: "all_chat_administrators", language: "zh"}:
			return `{"ok":false,"error_code":429,"description":"slow down for ` + menuTestToken + `","parameters":{"retry_after":1}}`
		default:
			return `{"ok":true,"result":true}`
		}
	})
	err := SyncMenu(t.Context(), upstream, newMenuTestCatalog(t), true)
	if err == nil || !strings.Contains(err.Error(), "permission denied") || !strings.Contains(err.Error(), "slow down") {
		t.Fatalf("sync menu error = %v, want both API failures", err)
	}
	if strings.Contains(err.Error(), menuTestToken) {
		t.Errorf("sync menu error leaked the token: %v", err)
	}
	if attempts != 4 {
		t.Errorf("menu requests = %d, want 4 even when some fail", attempts)
	}
}

type menuDestination struct {
	scope    string
	language string
}

func readMenuDestination(t *testing.T, req *http.Request) menuDestination {
	t.Helper()
	if err := req.ParseMultipartForm(1 << 20); err != nil {
		t.Fatalf("parse menu form: %v", err)
	}
	var scope struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal([]byte(req.FormValue("scope")), &scope); err != nil {
		t.Fatalf("decode command scope: %v", err)
	}
	return menuDestination{scope: scope.Type, language: req.FormValue("language_code")}
}

const menuTestToken = "123:fake-menu-secret"

type menuTestTransport func(*http.Request) (*http.Response, error)

func (f menuTestTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func newMenuTestBot(t *testing.T, respond func(*http.Request) string) *bot.Bot {
	t.Helper()
	client := &http.Client{Transport: menuTestTransport(func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(respond(req)))}, nil
	})}
	upstream, err := bot.New(menuTestToken, bot.WithSkipGetMe(), bot.WithHTTPClient(time.Second, client))
	if err != nil {
		t.Fatalf("create bot: %v", err)
	}
	return upstream
}

func newMenuTestCatalog(t *testing.T) *i18n.Catalog {
	t.Helper()
	catalog := i18n.New(i18n.Deps{})
	if err := catalog.Register("commands", translations); err != nil {
		t.Fatalf("register command translations: %v", err)
	}
	return catalog
}
