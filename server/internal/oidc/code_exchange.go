package oidc

import (
	"context"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"
)

// CodeTokens are server-private evidence. They are never persisted in browser
// storage or returned by the Admin session API.
type CodeTokens struct {
	idToken           string
	accessToken       string
	binding, exchange [32]byte
}

func (t CodeTokens) IDToken() string     { return t.idToken }
func (t CodeTokens) AccessToken() string { return t.accessToken }
func (t CodeTokens) String() string      { return "[redacted OIDC tokens]" }

// ExchangeCode uses only the consumed browser transaction's original provider
// destination and PKCE verifier. The callback owns its single Consume/Exchange.
func (f *Fetcher) ExchangeCode(ctx context.Context, completion LoginCompletion, registry *SecretRegistry, code string) (tokens CodeTokens, err error) {
	t := completion.transaction
	issuer := t.trust.Issuer
	if !completion.hasExchangeBinding() || !issuer.Enabled || !issuer.BrowserEnabled() || issuer.ClientID == "" || issuer.RedirectURI == "" ||
		len(code) == 0 || len(code) > 4096 || len(t.verifier) < 43 || len(t.verifier) > 128 {
		return CodeTokens{}, ErrInvalidToken
	}
	if _, err := endpointURL(t.tokenEndpoint); err != nil {
		return CodeTokens{}, err
	}
	form := url.Values{"grant_type": {"authorization_code"}, "code": {code}, "code_verifier": {t.verifier},
		"redirect_uri": {issuer.RedirectURI}, "client_id": {issuer.ClientID}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.tokenEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return CodeTokens{}, ErrFetch
	}
	if issuer.SecretRef != "" {
		secret, err := registry.load(issuer, t.tokenEndpoint)
		if err != nil {
			return CodeTokens{}, err
		}
		// OAuth client_secret_basic encodes both credentials as form components
		// before HTTP Basic encoding (RFC 6749 section 2.3.1).
		req.SetBasicAuth(url.QueryEscape(issuer.ClientID), url.QueryEscape(secret))
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	response, err := f.do(req)
	if err != nil {
		return CodeTokens{}, ErrFetch
	}
	defer func() {
		if closeErr := closeFetchBody(response.Body); closeErr != nil {
			tokens = CodeTokens{}
			if err == nil {
				err = closeErr
			} else if !errors.Is(err, closeErr) {
				err = errors.Join(err, closeErr)
			}
		}
	}()
	contentType, _, typeErr := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if typeErr != nil || contentType != "application/json" || response.StatusCode != http.StatusOK || response.ContentLength > 64<<10 || response.Header.Get("Content-Encoding") != "" {
		return CodeTokens{}, ErrFetch
	}
	raw, err := io.ReadAll(io.LimitReader(response.Body, (64<<10)+1))
	var result struct {
		IDToken     string `json:"id_token"`
		AccessToken string `json:"access_token"`
		TokenType   string `json:"token_type"`
	}
	if err != nil || len(raw) > 64<<10 || decodeJSON(raw, &result) != nil || result.IDToken == "" ||
		len(result.IDToken) > maxTokenBytes || len(result.AccessToken) > maxTokenBytes || !strings.EqualFold(result.TokenType, "Bearer") {
		return CodeTokens{}, ErrInvalidToken
	}
	binding := t.exchangeBinding
	return CodeTokens{idToken: result.IDToken, accessToken: result.AccessToken, binding: binding, exchange: evidenceDigest("code-exchange", struct{ Binding, Code, ID, Access [32]byte }{binding, evidenceDigest("authorization-code", code), evidenceDigest("credential", result.IDToken), evidenceDigest("access-token", result.AccessToken)})}, nil
}
