package console

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/INKCR0W/yabot/internal/platform/miniapp/api"
	"github.com/INKCR0W/yabot/internal/tenant/prefs"
)

func (c *Console) setLanguage(w http.ResponseWriter, r *http.Request) {
	var request map[string]*string
	if err := api.DecodeJSON(r, &request); err != nil {
		if _, ok := errors.AsType[*json.UnmarshalTypeError](err); ok {
			c.writeError(w, r, 0, prefs.ErrInvalidLanguage, nil)
		} else {
			c.writeError(w, r, 0, fmt.Errorf("%w: %w", errBadRequest, err), nil)
		}
		return
	}
	lang := request["language"]
	if len(request) != 1 || lang == nil {
		c.writeError(w, r, 0, prefs.ErrInvalidLanguage, nil)
		return
	}
	ctx := r.Context()
	identity, _ := api.IdentityFrom(ctx)
	if err := c.deps.Prefs.SetLanguage(ctx, identity.UserID, *lang); err != nil {
		c.writeError(w, r, 0, err, nil)
		return
	}
	c.deps.API.WriteJSON(w, http.StatusOK, struct {
		Language string `json:"language"`
	}{Language: *lang})
}
