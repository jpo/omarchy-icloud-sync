package icloud

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/jpo/omarchy-icloud-sync/internal/models"
)

const (
	clientBuildNumber     = "2534Project66"
	clientMasteringNumber = "2534B22"
	pcsSleepTime          = 5 * time.Second
	pcsMaxRetries         = 10
	maxAuthResponseBytes  = 4 << 20 // 4 MiB safety cap on auth/setup JSON responses
)

// APIError captures an HTTP or JSON error returned by Apple's iCloud APIs.
type APIError struct {
	StatusCode int
	Code       string
	Reason     string
	Body       []byte
}

func (e *APIError) Error() string {
	if e.Reason != "" && e.StatusCode != 0 {
		return fmt.Sprintf("iCloud API error (HTTP %d): %s", e.StatusCode, e.Reason)
	}
	if e.Reason != "" {
		return fmt.Sprintf("iCloud API error: %s", e.Reason)
	}
	return fmt.Sprintf("iCloud API error (HTTP %d)", e.StatusCode)
}

// TrustedPhone represents an Apple 2FA trusted phone number for SMS delivery.
type TrustedPhone struct {
	ID             any    `json:"id"`
	NumberWithDial string `json:"numberWithDialCode"`
	NonFTEU        *bool  `json:"nonFTEU,omitempty"`
	PushMode       string `json:"pushMode,omitempty"`
}

// TrustedDevice represents an Apple 2SA trusted device.
type TrustedDevice struct {
	DeviceID    string `json:"deviceId"`
	DeviceType  string `json:"deviceType"`
	DeviceName  string `json:"deviceName"`
	PhoneNumber string `json:"phoneNumber"`
	AreaCode    string `json:"areaCode"`
	Raw         map[string]any
}

// Client manages Apple ID authentication, 2FA/2SA verification, session trust, and webservice URLs.
type Client struct {
	AppleID       string
	ChinaMainland bool

	idmsaEndpoint string
	authEndpoint  string
	homeEndpoint  string
	setupEndpoint string

	session     *Session
	params      map[string]string
	accountData map[string]any
	webservices map[string]map[string]any

	requiresMFA    bool
	trustedPhone   *TrustedPhone
	twoFactorMode  string
	driveInitialized bool
}

// NewClient constructs a Client bound to a persisted session directory.
func NewClient(appleID, sessionDir string, chinaMainland bool) (*Client, error) {
	suffix := ""
	if chinaMainland {
		suffix = ".cn"
	}
	idmsa := "https://idmsa.apple.com"
	home := "https://www.icloud.com" + suffix
	setup := "https://setup.icloud.com" + suffix + "/setup/ws/1"

	sess, err := NewSession(appleID, sessionDir, home)
	if err != nil {
		return nil, err
	}

	return &Client{
		AppleID:       appleID,
		ChinaMainland: chinaMainland,
		idmsaEndpoint: idmsa,
		authEndpoint:  idmsa + "/appleauth/auth",
		homeEndpoint:  home,
		setupEndpoint: setup,
		session:       sess,
		params: map[string]string{
			"clientBuildNumber":     clientBuildNumber,
			"clientMasteringNumber": clientMasteringNumber,
			"clientId":              sess.ClientID(),
		},
		accountData: map[string]any{},
	}, nil
}

// Session returns the underlying HTTP session.
func (c *Client) Session() *Session { return c.session }

// ParamsCopy returns a snapshot of the default iCloud query params (including dsid).
func (c *Client) ParamsCopy() map[string]string {
	out := make(map[string]string, len(c.params))
	for k, v := range c.params {
		out[k] = v
	}
	return out
}

func (c *Client) authHeaders(overrides map[string]string) map[string]string {
	fdClientInfo, _ := json.Marshal(map[string]string{
		"U": defaultUserAgent,
		"L": "en-US",
		"Z": "GMT+00:00",
		"V": "1.1",
		"F": "",
	})
	h := map[string]string{
		"Accept":                          "application/json, text/javascript",
		"Content-Type":                    "application/json",
		"Referer":                         c.idmsaEndpoint,
		"X-Apple-OAuth-Client-Id":         appleWidgetKey,
		"X-Apple-OAuth-Client-Type":       "firstPartyAuth",
		"X-Apple-OAuth-Redirect-URI":      c.homeEndpoint,
		"X-Apple-OAuth-Require-Grant-Code": "true",
		"X-Apple-OAuth-Response-Mode":     "web_message",
		"X-Apple-OAuth-Response-Type":     "code",
		"X-Apple-OAuth-State":             c.session.ClientID(),
		"X-Apple-Frame-Id":                c.session.ClientID(),
		"X-Apple-Widget-Key":              appleWidgetKey,
		"X-Apple-FD-Client-Info":          string(fdClientInfo),
	}
	if scnt := c.session.GetData("scnt"); scnt != "" {
		h["scnt"] = scnt
	}
	if sid := c.session.GetData("session_id"); sid != "" {
		h["X-Apple-ID-Session-Id"] = sid
	}
	if attrs := c.session.GetData("auth_attributes"); attrs != "" {
		h["X-Apple-Auth-Attributes"] = attrs
	}
	for k, v := range overrides {
		h[k] = v
	}
	return h
}

// IsTrustedSession returns true when Apple marks the session as a trusted browser.
func (c *Client) IsTrustedSession() bool {
	v, _ := c.accountData["hsaTrustedBrowser"].(bool)
	return v
}

func (c *Client) hsaVersion() int {
	dsInfo, ok := c.accountData["dsInfo"].(map[string]any)
	if !ok {
		return 0
	}
	if f, ok := dsInfo["hsaVersion"].(float64); ok {
		return int(f)
	}
	return 0
}

func (c *Client) isMFARequired() bool {
	hsaChal, _ := c.accountData["hsaChallengeRequired"].(bool)
	return hsaChal || !c.IsTrustedSession() || c.requiresMFA
}

// Requires2FA returns true if Apple requires HSA2 2FA verification.
func (c *Client) Requires2FA() bool {
	return c.isMFARequired() && (c.hsaVersion() == 2 || c.requiresMFA)
}

// Requires2SA returns true if Apple requires legacy two-step verification.
func (c *Client) Requires2SA() bool {
	return c.isMFARequired() && c.hsaVersion() == 1
}

// TwoFactorMode returns "sms" or "trusted_device" (best-effort hint for CLI prompt).
func (c *Client) TwoFactorMode() string {
	if c.twoFactorMode != "" {
		return c.twoFactorMode
	}
	return "trusted_device"
}

// TrustedPhoneInfo returns the detected trusted phone number if available.
func (c *Client) TrustedPhoneInfo() *TrustedPhone {
	return c.trustedPhone
}

func (c *Client) updateAccountState(data map[string]any) {
	c.accountData = data
	if dsInfo, ok := data["dsInfo"].(map[string]any); ok {
		if dsid, ok := dsInfo["dsid"].(string); ok && dsid != "" {
			c.params["dsid"] = dsid
		} else if dsidNum, ok := dsInfo["dsid"].(float64); ok {
			c.params["dsid"] = fmt.Sprintf("%.0f", dsidNum)
		}
	}
	if wsRaw, ok := data["webservices"].(map[string]any); ok {
		ws := make(map[string]map[string]any, len(wsRaw))
		for k, v := range wsRaw {
			if m, ok := v.(map[string]any); ok {
				ws[k] = m
			}
		}
		c.webservices = ws
	}
}

// AuthenticateCached validates and reuses a cached trusted session without needing a password.
func (c *Client) AuthenticateCached(ctx context.Context) error {
	if c.session.GetData("session_token") == "" {
		return &models.AuthRequiredError{Msg: "No cached iCloud session found. Run 'icloud-sync login' first."}
	}
	if err := c.validateToken(ctx); err == nil {
		if !c.isMFARequired() {
			return nil
		}
	} else {
		// A rejected validation request may still be recoverable by accountLogin.
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.StatusCode < 400 || apiErr.StatusCode >= 500 || apiErr.StatusCode == http.StatusTooManyRequests {
			return cachedSessionError(err)
		}
	}
	// A stale cookie can still be renewed using the cached trust token.
	if err := c.authenticateWithToken(ctx, true); err != nil {
		return cachedSessionError(err)
	}
	if c.isMFARequired() {
		return &models.AuthRequiredError{Msg: "iCloud requires two-factor verification. Run 'icloud-sync reauth'."}
	}
	return nil
}

func cachedSessionError(err error) error {
	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusTooManyRequests {
		return &models.RateLimitError{Msg: "iCloud rate-limited session validation", Err: err}
	}
	if apiErr != nil && apiErr.StatusCode >= 500 {
		return err
	}
	if (apiErr != nil && apiErr.StatusCode == http.StatusForbidden) || isAuthAPIError(err) {
		return &models.AuthRequiredError{Msg: "Cached iCloud session expired or requires 2FA. Run 'icloud-sync reauth'.", Err: err}
	}
	return err
}

// AuthenticateWithPassword logs in using Apple SRP-6a + password.
// If 2FA is required, this returns nil and Requires2FA() will be true.
func (c *Client) AuthenticateWithPassword(ctx context.Context, password string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if password == "" {
		return &models.AuthRequiredError{Msg: "Apple ID password cannot be empty"}
	}
	if c.session.GetData("session_token") != "" {
		err := c.AuthenticateCached(ctx)
		if err == nil || !errors.Is(err, models.ErrAuthRequired) {
			return err
		}
	}
	return c.AuthenticateFresh(ctx, password)
}

// AuthenticateFresh starts a new password login while keeping the previous
// session on disk until the new login and any required verification succeed.
func (c *Client) AuthenticateFresh(ctx context.Context, password string) error {
	if password == "" {
		return &models.AuthRequiredError{Msg: "Apple ID password cannot be empty"}
	}
	if err := c.srpLogin(ctx, password); err != nil {
		return err
	}
	if c.requiresMFA {
		return nil
	}
	if err := c.authenticateWithToken(ctx, true); err != nil {
		return err
	}
	if !c.requiresMFA {
		return c.session.CommitLogin()
	}
	return nil
}

func (c *Client) validateToken(ctx context.Context) error {
	if c.session.GetCookie("X-APPLE-WEBAUTH-TOKEN") == "" {
		return &APIError{StatusCode: 421, Reason: "Missing X-APPLE-WEBAUTH-TOKEN cookie"}
	}
	resp, err := c.session.Do(ctx, http.MethodPost, c.setupEndpoint+"/validate", RequestOptions{
		RawBody:        strings.NewReader("null"),
		ContentType:    "text/plain",
		AllowRedirects: true,
		Timeout:        30 * time.Second,
	})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := readBoundedBody(resp.Body, maxAuthResponseBytes)
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &APIError{StatusCode: resp.StatusCode, Reason: parseErrorReason(body, resp.Status), Body: body}
	}
	var parsed map[string]any
	if err := json.Unmarshal(body, &parsed); err != nil {
		return err
	}
	c.updateAccountState(parsed)
	return nil
}

func (c *Client) authenticateWithToken(ctx context.Context, requireTrust bool) error {
	token := c.session.GetData("session_token")
	if token == "" {
		return &models.AuthRequiredError{Msg: "No session token available"}
	}
	payload := map[string]any{
		"accountCountryCode": c.session.GetData("account_country"),
		"dsWebAuthToken":     token,
		"extended_login":     true,
		"trustToken":         c.session.GetData("trust_token"),
	}
	resp, err := c.session.Do(ctx, http.MethodPost, c.setupEndpoint+"/accountLogin", RequestOptions{
		JSONBody:       payload,
		AllowRedirects: true,
		Timeout:        30 * time.Second,
	})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := readBoundedBody(resp.Body, maxAuthResponseBytes)
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &APIError{StatusCode: resp.StatusCode, Reason: parseErrorReason(body, resp.Status), Body: body}
	}
	var parsed map[string]any
	if err := json.Unmarshal(body, &parsed); err != nil {
		return err
	}
	c.updateAccountState(parsed)
	if requireTrust && !c.IsTrustedSession() {
		c.requiresMFA = true
		return nil
	}
	c.requiresMFA = false
	return nil
}

func (c *Client) srpLogin(ctx context.Context, password string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	// Stage a new session generation in memory without clobbering disk until a real HTTP response arrives,
	// so a canceled login preserves previous cached tokens while a successful login fences off stale daemons.
	c.session.PrepareNewGeneration()
	c.requiresMFA = false
	hdrs := c.authHeaders(nil)
	// Step 1: authorize/signin (establishes initial IDMS session cookies)
	authResp, err := c.session.Do(ctx, http.MethodGet, c.authEndpoint+"/authorize/signin", RequestOptions{
		Params: map[string]string{
			"frame_id":      hdrs["X-Apple-OAuth-State"],
			"skVersion":     "7",
			"iframeid":      hdrs["X-Apple-OAuth-State"],
			"client_id":     hdrs["X-Apple-Widget-Key"],
			"response_type": hdrs["X-Apple-OAuth-Response-Type"],
			"redirect_uri":  hdrs["X-Apple-OAuth-Redirect-URI"],
			"response_mode": hdrs["X-Apple-OAuth-Response-Mode"],
			"state":         hdrs["X-Apple-OAuth-State"],
			"authVersion":   "latest",
		},
		AllowRedirects: true,
		Timeout:        30 * time.Second,
	})
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, authResp.Body)
	_ = authResp.Body.Close()

	// Step 2: SRP init
	srpClient, err := NewSRPClient(c.AppleID, password)
	if err != nil {
		return err
	}
	initPayload := map[string]any{
		"a":           base64.StdEncoding.EncodeToString(srpClient.PublicA()),
		"accountName": c.AppleID,
		"protocols":   []string{string(SRPProtocolS2K), string(SRPProtocolS2KFO)},
	}
	initResp, err := c.session.Do(ctx, http.MethodPost, c.authEndpoint+"/signin/init", RequestOptions{
		JSONBody:       initPayload,
		Headers:        c.authHeaders(nil),
		AllowRedirects: true,
		Timeout:        30 * time.Second,
	})
	if err != nil {
		return err
	}
	defer initResp.Body.Close()
	initBody, err := readBoundedBody(initResp.Body, maxAuthResponseBytes)
	if err != nil {
		return err
	}
	if initResp.StatusCode < 200 || initResp.StatusCode >= 300 {
		return &models.AuthRequiredError{
			Msg: fmt.Sprintf("Failed to initiate Apple SRP authentication (HTTP %d): %s", initResp.StatusCode, parseErrorReason(initBody, initResp.Status)),
		}
	}

	var initData struct {
		Salt      string `json:"salt"`
		B         string `json:"b"`
		C         string `json:"c"`
		Iteration int    `json:"iteration"`
		Protocol  string `json:"protocol"`
	}
	if err := json.Unmarshal(initBody, &initData); err != nil {
		return fmt.Errorf("failed to parse SRP init response: %w", err)
	}
	salt, err := base64.StdEncoding.DecodeString(initData.Salt)
	if err != nil {
		return fmt.Errorf("invalid SRP salt: %w", err)
	}
	bBytes, err := base64.StdEncoding.DecodeString(initData.B)
	if err != nil {
		return fmt.Errorf("invalid SRP server public key: %w", err)
	}

	m1, m2, _, err := srpClient.ProcessChallenge(salt, bBytes, initData.Iteration, SRPProtocol(initData.Protocol))
	if err != nil {
		return err
	}

	// Step 3: SRP complete
	trustTokens := []string{}
	if tt := c.session.GetData("trust_token"); tt != "" {
		trustTokens = append(trustTokens, tt)
	}
	completePayload := map[string]any{
		"accountName": c.AppleID,
		"c":           initData.C,
		"m1":          base64.StdEncoding.EncodeToString(m1),
		"m2":          base64.StdEncoding.EncodeToString(m2),
		"rememberMe":  true,
		"trustTokens": trustTokens,
	}
	compResp, err := c.session.Do(ctx, http.MethodPost, c.authEndpoint+"/signin/complete", RequestOptions{
		Params:         map[string]string{"isRememberMeEnabled": "true"},
		JSONBody:       completePayload,
		Headers:        c.authHeaders(nil),
		AllowRedirects: true,
		Timeout:        30 * time.Second,
	})
	if err != nil {
		return err
	}
	defer compResp.Body.Close()
	compBody, err := readBoundedBody(compResp.Body, maxAuthResponseBytes)
	if err != nil {
		return err
	}

	if compResp.StatusCode == http.StatusConflict {
		// 409 indicates HSA2 2FA challenge required
		c.requiresMFA = true
		c.probeMFAChallenge(ctx)
		return nil
	}
	if compResp.StatusCode == http.StatusPreconditionFailed {
		return &models.AuthRequiredError{Msg: "Apple account requires repair/terms acceptance on https://icloud.com"}
	}
	if compResp.StatusCode < 200 || compResp.StatusCode >= 300 {
		return &models.AuthRequiredError{
			Msg: fmt.Sprintf("Invalid Apple ID or password (HTTP %d): %s", compResp.StatusCode, parseErrorReason(compBody, compResp.Status)),
		}
	}
	return nil
}

// probeMFAChallenge inspects /appleauth/auth to detect trusted phone / SMS fallback and trigger device prompt.
func (c *Client) probeMFAChallenge(ctx context.Context) {
	resp, err := c.session.Do(ctx, http.MethodGet, c.authEndpoint, RequestOptions{
		Headers:        c.authHeaders(map[string]string{"Accept": "application/json"}),
		AllowRedirects: true,
		Timeout:        20 * time.Second,
	})
	if err != nil {
		return
	}
	defer resp.Body.Close()
	body, err := readBoundedBody(resp.Body, maxAuthResponseBytes)
	if err != nil {
		return
	}

	var opts map[string]any
	if err := json.Unmarshal(body, &opts); err != nil {
		return
	}

	if mode, ok := opts["mode"].(string); ok && mode != "" {
		c.twoFactorMode = mode
	}
	c.trustedPhone = extractTrustedPhone(opts)

	// If account has trusted devices, ping Apple's trusted-device verify endpoint so a push prompt fires if needed.
	noTrusted, _ := opts["noTrustedDevices"].(bool)
	if !noTrusted && c.twoFactorMode != "sms" {
		c.twoFactorMode = "trusted_device"
		if r2, err := c.session.Do(ctx, http.MethodPut, c.authEndpoint+"/verify/trusteddevice", RequestOptions{
			Headers:        c.authHeaders(map[string]string{"Accept": "application/json"}),
			AllowRedirects: true,
			Timeout:        15 * time.Second,
		}); err == nil {
			_, _ = io.Copy(io.Discard, r2.Body)
			_ = r2.Body.Close()
		}
	}
}

// RequestSMSCode explicitly requests an SMS 2FA code to the trusted phone number.
func (c *Client) RequestSMSCode(ctx context.Context) error {
	if c.trustedPhone == nil {
		return errors.New("no trusted phone number available for SMS verification")
	}
	phonePayload := map[string]any{"id": c.trustedPhone.ID}
	if c.trustedPhone.NonFTEU != nil {
		phonePayload["nonFTEU"] = *c.trustedPhone.NonFTEU
	}
	resp, err := c.session.Do(ctx, http.MethodPut, c.authEndpoint+"/verify/phone", RequestOptions{
		JSONBody: map[string]any{
			"phoneNumber": phonePayload,
			"mode":        "sms",
		},
		Headers:        c.authHeaders(map[string]string{"Accept": "application/json"}),
		AllowRedirects: true,
		Timeout:        20 * time.Second,
	})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := readBoundedBody(resp.Body, maxAuthResponseBytes)
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &APIError{StatusCode: resp.StatusCode, Reason: parseErrorReason(body, resp.Status), Body: body}
	}
	c.twoFactorMode = "sms"
	return nil
}

// Validate2FACode verifies a 6-digit HSA2 code (trusted device or SMS) and trusts the session.
func (c *Client) Validate2FACode(ctx context.Context, code string) (bool, error) {
	code = strings.TrimSpace(code)
	if code == "" {
		return false, nil
	}

	var (
		endpoint string
		payload  map[string]any
		accept   = "application/json"
	)
	if c.twoFactorMode == "sms" && c.trustedPhone != nil {
		endpoint = c.authEndpoint + "/verify/phone/securitycode"
		phonePayload := map[string]any{"id": c.trustedPhone.ID}
		if c.trustedPhone.NonFTEU != nil {
			phonePayload["nonFTEU"] = *c.trustedPhone.NonFTEU
		}
		mode := c.trustedPhone.PushMode
		if mode == "" {
			mode = "sms"
		}
		payload = map[string]any{
			"phoneNumber":  phonePayload,
			"securityCode": map[string]string{"code": code},
			"mode":         mode,
		}
		accept = "application/json, text/plain"
	} else {
		endpoint = c.authEndpoint + "/verify/trusteddevice/securitycode"
		payload = map[string]any{
			"securityCode": map[string]string{"code": code},
		}
	}

	resp, err := c.session.Do(ctx, http.MethodPost, endpoint, RequestOptions{
		JSONBody:       payload,
		Headers:        c.authHeaders(map[string]string{"Accept": accept}),
		AllowRedirects: true,
		Timeout:        30 * time.Second,
	})
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	body, err := readBoundedBody(resp.Body, maxAuthResponseBytes)
	if err != nil {
		return false, err
	}

	accepted := resp.StatusCode >= 200 && resp.StatusCode < 300
	if !accepted && resp.StatusCode == http.StatusConflict {
		// Apple sometimes answers 409 with securityCode.valid=true when accepting the code.
		var parsed map[string]any
		if json.Unmarshal(body, &parsed) == nil {
			if sc, ok := parsed["securityCode"].(map[string]any); ok {
				if valid, ok := sc["valid"].(bool); ok && valid {
					accepted = true
				}
			}
		}
	}
	if !accepted && resp.StatusCode == http.StatusPreconditionFailed && resp.Header.Get("X-Apple-Repair-Session-Token") != "" {
		accepted = true
	}
	if !accepted {
		return false, nil
	}

	if err := c.TrustSession(ctx); err != nil {
		return true, err
	}
	return true, nil
}

// TrustSession marks this session as trusted so 2FA isn't prompted on every sync (~30 days).
func (c *Client) TrustSession(ctx context.Context) error {
	c.requiresMFA = false
	resp, err := c.session.Do(ctx, http.MethodGet, c.authEndpoint+"/2sv/trust", RequestOptions{
		Headers:        c.authHeaders(nil),
		AllowRedirects: true,
		Timeout:        30 * time.Second,
	})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := readBoundedBody(resp.Body, maxAuthResponseBytes)
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &APIError{StatusCode: resp.StatusCode, Reason: parseErrorReason(body, resp.Status), Body: body}
	}
	if err := c.authenticateWithToken(ctx, true); err != nil {
		return err
	}
	if c.isMFARequired() {
		return &models.AuthRequiredError{Msg: "Apple did not grant a trusted session after verification"}
	}
	return c.session.CommitLogin()
}

// ListTrustedDevices returns 2SA trusted devices (legacy two-step authentication).
func (c *Client) ListTrustedDevices(ctx context.Context) ([]TrustedDevice, error) {
	resp, err := c.session.Do(ctx, http.MethodGet, c.setupEndpoint+"/listDevices", RequestOptions{
		Params:         c.ParamsCopy(),
		AllowRedirects: true,
		Timeout:        30 * time.Second,
	})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := readBoundedBody(resp.Body, maxAuthResponseBytes)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &APIError{StatusCode: resp.StatusCode, Reason: parseErrorReason(body, resp.Status), Body: body}
	}
	var parsed struct {
		Devices []map[string]any `json:"devices"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, err
	}
	out := make([]TrustedDevice, 0, len(parsed.Devices))
	for _, raw := range parsed.Devices {
		td := TrustedDevice{Raw: raw}
		td.DeviceID, _ = raw["deviceId"].(string)
		td.DeviceType, _ = raw["deviceType"].(string)
		td.DeviceName, _ = raw["deviceName"].(string)
		td.PhoneNumber, _ = raw["phoneNumber"].(string)
		td.AreaCode, _ = raw["areaCode"].(string)
		out = append(out, td)
	}
	return out, nil
}

// SendVerificationCode sends a 2SA verification code to a trusted device.
func (c *Client) SendVerificationCode(ctx context.Context, dev TrustedDevice) (bool, error) {
	resp, err := c.session.Do(ctx, http.MethodPost, c.setupEndpoint+"/sendVerificationCode", RequestOptions{
		Params:         c.ParamsCopy(),
		JSONBody:       dev.Raw,
		AllowRedirects: true,
		Timeout:        30 * time.Second,
	})
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	body, err := readBoundedBody(resp.Body, maxAuthResponseBytes)
	if err != nil {
		return false, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return false, &APIError{StatusCode: resp.StatusCode, Reason: parseErrorReason(body, resp.Status), Body: body}
	}
	var parsed struct {
		Success bool `json:"success"`
	}
	_ = json.Unmarshal(body, &parsed)
	return parsed.Success, nil
}

// ValidateVerificationCode validates a 2SA verification code.
func (c *Client) ValidateVerificationCode(ctx context.Context, dev TrustedDevice, code string) (bool, error) {
	payload := make(map[string]any, len(dev.Raw)+2)
	for k, v := range dev.Raw {
		payload[k] = v
	}
	payload["verificationCode"] = code
	payload["trustBrowser"] = true
	resp, err := c.session.Do(ctx, http.MethodPost, c.setupEndpoint+"/validateVerificationCode", RequestOptions{
		Params:         c.ParamsCopy(),
		JSONBody:       payload,
		AllowRedirects: true,
		Timeout:        30 * time.Second,
	})
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return false, nil
	}
	if err := c.TrustSession(ctx); err != nil {
		return false, err
	}
	return !c.Requires2SA(), nil
}

// GetWebserviceURL resolves a required Apple webservice endpoint (e.g. "drivews", "docws").
func (c *Client) GetWebserviceURL(key string) (string, error) {
	entry, ok := c.webservices[key]
	if !ok || entry == nil {
		return "", fmt.Errorf("%w: iCloud webservice %q not available on this account", models.ErrICloudSync, key)
	}
	rawURL, _ := entry["url"].(string)
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return "", fmt.Errorf("%w: iCloud webservice %q has no URL", models.ErrICloudSync, key)
	}
	parsed, err := url.Parse(rawURL)
	if err != nil || !strings.EqualFold(parsed.Scheme, "https") || parsed.Hostname() == "" {
		return "", fmt.Errorf("%w: iCloud webservice %q returned invalid URL %q", models.ErrICloudSync, key, rawURL)
	}
	if !c.session.allowTestEndpoints && !isTrustedAppleTransferHost(parsed.Hostname()) {
		return "", fmt.Errorf("%w: iCloud webservice %q returned untrusted host %q", models.ErrICloudSync, key, parsed.Hostname())
	}
	return strings.TrimRight(rawURL, "/"), nil
}

// EnsureDrivePCS checks Apple's web-access / PCS consent state once per session (for ADP accounts).
func (c *Client) EnsureDrivePCS(ctx context.Context) error {
	if c.driveInitialized {
		return nil
	}
	resp, err := c.session.Do(ctx, http.MethodPost, c.setupEndpoint+"/requestWebAccessState", RequestOptions{
		Params:         c.ParamsCopy(),
		AllowRedirects: true,
		Timeout:        25 * time.Second,
	})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := readBoundedBody(resp.Body, maxAuthResponseBytes)
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// Non-fatal if endpoint returns 4xx/5xx on standard accounts; let Drive call surface real auth issues.
		slog.Debug("requestWebAccessState returned non-2xx", "status", resp.StatusCode)
		c.driveInitialized = true
		return nil
	}
	var state struct {
		IsICDRSDisabled      bool `json:"isICDRSDisabled"`
		IsDeviceConsentedPCS bool `json:"isDeviceConsentedForPCS"`
	}
	_ = json.Unmarshal(body, &state)
	if !state.IsICDRSDisabled {
		c.driveInitialized = true
		return nil
	}

	// Advanced Data Protection web access flow
	if !state.IsDeviceConsentedPCS {
		cr, err := c.session.Do(ctx, http.MethodPost, c.setupEndpoint+"/enableDeviceConsentForPCS", RequestOptions{
			Params:         c.ParamsCopy(),
			AllowRedirects: true,
			Timeout:        25 * time.Second,
		})
		if err == nil {
			_, _ = io.Copy(io.Discard, cr.Body)
			_ = cr.Body.Close()
		}
		for range pcsMaxRetries {
			time.Sleep(pcsSleepTime)
			r2, err := c.session.Do(ctx, http.MethodPost, c.setupEndpoint+"/requestWebAccessState", RequestOptions{
				Params:         c.ParamsCopy(),
				AllowRedirects: true,
				Timeout:        25 * time.Second,
			})
			if err != nil {
				break
			}
			b2, _ := readBoundedBody(r2.Body, maxAuthResponseBytes)
			_ = r2.Body.Close()
			var s2 struct {
				IsDeviceConsentedPCS bool `json:"isDeviceConsentedForPCS"`
			}
			_ = json.Unmarshal(b2, &s2)
			if s2.IsDeviceConsentedPCS {
				break
			}
		}
	}

	for attempt := range pcsMaxRetries {
		r, err := c.session.Do(ctx, http.MethodPost, c.setupEndpoint+"/requestPCS", RequestOptions{
			Params: c.ParamsCopy(),
			JSONBody: map[string]any{
				"appName":               "iclouddrive",
				"derivedFromUserAction": attempt == 0,
			},
			AllowRedirects: true,
			Timeout:        25 * time.Second,
		})
		if err != nil {
			return err
		}
		b, err := readBoundedBody(r.Body, maxAuthResponseBytes)
		_ = r.Body.Close()
		if err != nil {
			return err
		}
		var pr struct {
			Status  string `json:"status"`
			Message string `json:"message"`
		}
		_ = json.Unmarshal(b, &pr)
		if pr.Status == "success" {
			c.driveInitialized = true
			return nil
		}
		if pr.Message == "Requested the device to upload cookies." || pr.Message == "Cookies not available yet on server." {
			time.Sleep(pcsSleepTime)
			continue
		}
		return fmt.Errorf("%w: unable to obtain iCloud Drive PCS web access: %s", models.ErrICloudSync, pr.Message)
	}
	return fmt.Errorf("%w: timed out waiting for iCloud Drive PCS web access", models.ErrICloudSync)
}

func extractTrustedPhone(opts map[string]any) *TrustedPhone {
	parseOne := func(raw any) *TrustedPhone {
		m, ok := raw.(map[string]any)
		if !ok || m["id"] == nil {
			return nil
		}
		tp := &TrustedPhone{ID: m["id"]}
		tp.NumberWithDial, _ = m["numberWithDialCode"].(string)
		tp.PushMode, _ = m["pushMode"].(string)
		if b, ok := m["nonFTEU"].(bool); ok {
			tp.NonFTEU = &b
		}
		return tp
	}
	if tp := parseOne(opts["trustedPhoneNumber"]); tp != nil {
		return tp
	}
	if pnv, ok := opts["phoneNumberVerification"].(map[string]any); ok {
		if tp := parseOne(pnv["trustedPhoneNumber"]); tp != nil {
			return tp
		}
		if list, ok := pnv["trustedPhoneNumbers"].([]any); ok {
			for _, item := range list {
				if tp := parseOne(item); tp != nil {
					return tp
				}
			}
		}
	}
	if list, ok := opts["trustedPhoneNumbers"].([]any); ok {
		for _, item := range list {
			if tp := parseOne(item); tp != nil {
				return tp
			}
		}
	}
	return nil
}

func parseErrorReason(body []byte, fallback string) string {
	var m map[string]any
	if err := json.Unmarshal(body, &m); err == nil {
		for _, k := range []string{"errorMessage", "reason", "errorReason", "error"} {
			if s, ok := m[k].(string); ok && s != "" {
				return s
			}
		}
		if list, ok := m["serviceErrors"].([]any); ok && len(list) > 0 {
			if first, ok := list[0].(map[string]any); ok {
				if msg, ok := first["message"].(string); ok && msg != "" {
					return msg
				}
			}
		}
	}
	return fallback
}
