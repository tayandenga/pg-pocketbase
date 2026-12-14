package apis

import (
	"encoding/json/v2"
	"net/http"

	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/subscriptions"
	"github.com/pocketbase/pocketbase/ui"
)

const (
	oauth2SubscriptionTopic               string = "@oauth2"
	oauth2RedirectFailurePath             string = "../_/#/auth/oauth2-redirect-failure"
	oauth2RedirectSuccessPath             string = "../_/#/auth/oauth2-redirect-success"
	oauth2RedirectAppleNameStoreKeyPrefix string = "@redirect_name_"
)

type oauth2RedirectData struct {
	State string `form:"state" json:"state"`
	Code  string `form:"code" json:"code"`
	Error string `form:"error" json:"error,omitempty"`

	// returned by Apple only
	AppleUser string `form:"user" json:"-"`
}

func oauth2SubscriptionRedirect(e *core.RequestEvent) error {
	data := oauth2RedirectData{}

	if e.Request.Method == http.MethodPost {
		if err := e.BindBody(&data); err != nil {
			e.App.Logger().Debug("Failed to read OAuth2 redirect data", "error", err)
			return failureRedirect(e)
		}
	} else {
		query := e.Request.URL.Query()
		data.State = query.Get("state")
		data.Code = query.Get("code")
		data.Error = query.Get("error")
	}

	if data.State == "" {
		e.App.Logger().Debug("Missing OAuth2 state parameter")
		return failureRedirect(e)
	}

	client, err := e.App.SubscriptionsBroker().ClientById(data.State)
	if err != nil || client.IsDiscarded() || !client.HasSubscription(oauth2SubscriptionTopic) {
		e.App.Logger().Debug("Missing or invalid OAuth2 subscription client", "error", err, "clientId", data.State)
		return failureRedirect(e)
	}
	defer client.Unsubscribe(oauth2SubscriptionTopic)

	// additional check to minimize the risk of XSRF attack vectors
	//
	// note: custom registered clients (aka. those without IP in the store)
	// are excluded from the check for backward compatibility
	clientIP, _ := client.Get(RealtimeClientIPKey).(string)
	if clientIP != "" && clientIP != e.RealIP() {
		e.App.Logger().Debug("The client IP that completed the authentication is different from the one that initialized the OAuth2 realtime connection")
		return failureRedirect(e)
	}

	// temporary store the Apple user's name so that it can be later retrieved with the authWithOAuth2 call
	// (see https://github.com/pocketbase/pocketbase/issues/7090)
	if data.AppleUser != "" && data.Error == "" && data.Code != "" {
		nameErr := storeAppleRedirectName(
			e.App,
			oauth2RedirectAppleNameStoreKeyPrefix+data.Code,
			data.AppleUser,
		)
		if nameErr != nil {
			// non-critical error
			e.App.Logger().Debug("Failed to parse and load Apple Redirect name data", "error", nameErr)
		}
	}

	encodedData, err := json.Marshal(data)
	if err != nil {
		e.App.Logger().Debug("Failed to marshalize OAuth2 redirect data", "error", err)
		return failureRedirect(e)
	}

	msg := subscriptions.Message{
		Name: oauth2SubscriptionTopic,
		Data: encodedData,
	}

	client.Send(msg)

	if data.Error != "" || data.Code == "" {
		e.App.Logger().Debug("Failed OAuth2 redirect due to an error or missing code parameter", "error", data.Error, "clientId", data.State)
		return failureRedirect(e)
	}

	return successRedirect(e)
}

func redirectStatusCode(e *core.RequestEvent) int {
	if e.Request.Method != http.MethodGet {
		return http.StatusSeeOther
	}

	return http.StatusTemporaryRedirect
}

func failureRedirect(e *core.RequestEvent) error {
	// fallback if UI is not bundled
	if ui.DistDirFS == nil {
		return e.String(http.StatusOK, "Failed to authenticate. You can close this window and go back to the app to try again.")
	}

	return e.Redirect(redirectStatusCode(e), oauth2RedirectFailurePath)
}

func successRedirect(e *core.RequestEvent) error {
	// fallback if UI is not bundled
	if ui.DistDirFS == nil {
		return e.HTML(http.StatusOK, "Auth completed. You can close this window and go back to the app.")
	}

	return e.Redirect(redirectStatusCode(e), oauth2RedirectSuccessPath)
}

// storeAppleRedirectName and retrieveAppleRedirectName are defined in
// oauth2_apple_name_{postgres,sqlite}.go (build-tag pair).
