package integration_test

// Crosses production provider verification, authn orchestration, durable
// current authority, output framing and public Connect clients. Fixtures are
// opt-in and isolated; all data/authority owners are the ordinary composition.
import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/pb/graph/v1/graphv1connect"
	"golang.org/x/net/http2"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

func TestNativeLoginFullAppEndUser(t *testing.T) {
	binary := os.Getenv("LANTERN_NATIVE_APP_TEST_BINARY")
	if binary == "" {
		t.Skip("requires the isolated controlled Native App runner")
	}
	if !filepath.IsAbs(binary) {
		t.Fatal("the controlled App test binary must have an absolute path")
	}
	root := securityProvisioningDirectory(t)
	roots := filepath.Join(root, "oidc.pem")
	if err := createPrivateTestFile(roots, nil); err != nil {
		t.Fatal(err)
	}
	fixture := newNativeLoginWireFixture(t, root, roots)
	ca, err := os.ReadFile(roots)
	if err != nil {
		t.Fatal(err)
	}
	const clientID = "fixture.apps.googleusercontent.com"
	input := securityProvisioningIntent(t, root, nativeGoogleIssuer, 1, true, false)
	profile := input["issuers"].([]map[string]any)[0]
	profile["algorithms"] = []string{"RS256"}
	profile["native_clients"] = []map[string]string{{"id": "google", "kind": "google_id_token", "client_id": clientID}}
	input["root_ca_pem"] = string(ca)
	input["private_origins"] = map[string][]string{
		nativeGoogleIssuer: {"127.0.0.1/32"}, "https://www.googleapis.com": {"127.0.0.1/32"},
	}
	raw, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	env := securityProvisioningEnvironment(string(raw))
	operator := filepath.Join(root, "operator")
	if output, err := securityProvisioningCommand(t, binary, env, "provision-security", "--operator-directory", operator); err != nil {
		t.Fatalf("Native App provisioning failed: %v\n%s", err, output)
	}
	address := securityProvisioningAddress(t)
	_, port, err := net.SplitHostPort(address)
	if err != nil {
		t.Fatal(err)
	}
	graph := filepath.Join(t.TempDir(), "graph")
	env = append(env, "LANTERN_DATA_DIR="+graph, "LANTERN_PORT="+port, "LANTERN_METRICS_ADDR=", "LANTERN_BACKUP_ENABLED=false",
		"LANTERN_BACKUP_RESTORE_ON_START=false", "LANTERN_DRAIN_DELAY_SECONDS=0")
	if output, err := securityProvisioningCommand(t, binary, env, "init-security"); err != nil {
		t.Fatalf("Native App initialization failed: %v\n%s", err, output)
	}
	env = append(env, securityProvisioningAuthorCustodyEnv(t))
	securityProvisioningGraphAuthors(t, binary, operator, []string{graph}, [][]string{env})
	origin := "http://" + address
	stop := securityProvisioningStart(t, binary, env, origin)

	ctx := t.Context()
	transport := &http.Client{Transport: authIngressRoundTripper{h2cClient().Transport}}
	native := graphv1connect.NewLanternNativeAuthServiceClient(transport, origin)
	control := graphv1connect.NewLanternSecurityServiceClient(transport, origin)
	start, err := native.BeginNativeLogin(ctx, connect.NewRequest(&pb.BeginNativeLoginRequest{Issuer: nativeGoogleIssuer, ClientProfileId: "google"}))
	if err != nil {
		t.Fatal("Native App login start", err)
	}
	idToken := fixture.token(t, nativeGoogleIssuer, clientID, "admin", "", nil)
	request := connect.NewRequest(&pb.CompleteNativeLoginRequest{AttemptId: start.Msg.GetAttemptId(), CompletionSecret: start.Msg.GetCompletionSecret(),
		Provider: &pb.CompleteNativeLoginRequest_Google{Google: &pb.GoogleNativeCredential{IdToken: idToken}}})
	request.Header().Set("Lantern-Native-Affinity", start.Msg.GetAffinity())
	issued, err := native.CompleteNativeLogin(ctx, request)
	if err != nil {
		t.Fatal("Native App login completion", err)
	}
	credential := issued.Msg.GetCredential()
	session := issued.Msg.GetSession()
	if !strings.HasPrefix(credential, "lnu1_") || session.GetCredentialProfile() != "native_end_user" ||
		session.GetIdentity().GetIssuer() != nativeGoogleIssuer || session.GetIdentity().GetSubject() != "admin" ||
		session.GetAuthTime() != nil || session.GetExpiresAt().AsTime().Sub(session.GetCreatedAt().AsTime()) != 8*time.Hour {
		t.Fatal("Native App did not issue the expected end-user session")
	}
	if _, err := control.GetCurrentPrincipal(ctx, securityWireRequest(idToken, &pb.GetCurrentPrincipalRequest{})); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatal("provider ID token was accepted as a public Bearer token", err)
	}

	// An ordinary Security change requires an EndUser and the seed's Security
	// write grant. A data call alone cannot distinguish the actor class.
	calls := fixture.fetches.Load()
	role := &pb.SecurityRole{Id: "native_ordinary_fixture", Rules: []*pb.SecurityRule{{Id: "read", Permission: pb.SecurityPermission_SECURITY_PERMISSION_READ,
		ResourceKind: pb.SecurityResource_SECURITY_RESOURCE_DATA, Resource: &pb.SecurityRule_Prefix{Prefix: "native:"}}}}
	change := &pb.SecurityChange{Operation: &pb.SecurityChange_PutRole{PutRole: role}}
	nativeWireApply(t, ctx, control, credential, change)
	nativeWireAwait(t, ctx, func() error {
		got, err := control.GetRole(ctx, securityWireRequest(credential, &pb.GetRoleRequest{Id: role.Id}))
		if err == nil && !proto.Equal(got.Msg.GetRole(), role) {
			t.Fatal("Native App did not retain the authorized Role change")
		}
		return err
	})
	if fixture.fetches.Load() != calls {
		t.Fatal("Native App fetched provider metadata during session management use")
	}
	stop()
}

func runNativeLoginWireGate(t *testing.T, ctx context.Context, f *nativeLoginWireFixture, servers []*httptest.Server, controls []graphv1connect.LanternSecurityServiceClient, admin string, transport *http.Client, exportBoundary *atomic.Pointer[currentExportBoundary], serving *nativeFixtureServingOptions) {
	t.Helper()
	native := graphv1connect.NewLanternNativeAuthServiceClient(transport, servers[0].URL)
	data := graphv1connect.NewLanternServiceClient(transport, servers[0].URL)
	if serving != nil {
		t.Run("native fixture serving export", func(t *testing.T) {
			runNativeFixtureServing(t, ctx, f, native, data, controls[0], admin, transport, servers[0].URL, serving)
		})
		return
	}
	t.Run("ambiguous native wire rejected before provider work", func(t *testing.T) {
		field := func(n protowire.Number, value string) []byte {
			return protowire.AppendString(protowire.AppendTag(nil, n, protowire.BytesType), value)
		}
		valid, _ := proto.Marshal(&pb.BeginNativeLoginRequest{Issuer: nativeGoogleIssuer, ClientProfileId: "google"})
		for _, extra := range [][]byte{field(1, nativeGoogleIssuer), field(100, "unknown")} {
			before := f.fetches.Load()
			request, err := http.NewRequestWithContext(ctx, http.MethodPost, servers[0].URL+graphv1connect.LanternNativeAuthServiceBeginNativeLoginProcedure, bytes.NewReader(append(bytes.Clone(valid), extra...)))
			if err != nil {
				t.Fatal(err)
			}
			request.Header.Set("Content-Type", "application/proto")
			response, err := transport.Do(request)
			if err != nil {
				// A decoder rejection precedes login output binding. The existing
				// current-v2 final-Write fence then closes the HTTP/2 stream rather
				// than emitting an unbound response. Do not admit arbitrary errors.
				var streamError http2.StreamError
				if !errors.As(err, &streamError) || streamError.Code != http2.ErrCodeInternal {
					t.Fatal("unexpected native wire failure", err)
				}
			} else {
				_, _ = io.Copy(io.Discard, response.Body)
				_ = response.Body.Close()
				if response.StatusCode != http.StatusBadRequest {
					t.Fatal("ambiguous native input accepted", response.StatusCode)
				}
			}
			if f.fetches.Load() != before {
				t.Fatal("ambiguous native input reached provider work")
			}
		}
	})
	begin := func(issuer, profile string) *pb.BeginNativeLoginResponse {
		t.Helper()
		// This read waits for the same owner's ordinary renewal after prior Apply.
		nativeWireAwait(t, ctx, func() error {
			_, e := controls[0].GetCurrentPrincipal(ctx, securityWireRequest(admin, &pb.GetCurrentPrincipalRequest{}))
			return e
		})
		got, err := native.BeginNativeLogin(ctx, connect.NewRequest(&pb.BeginNativeLoginRequest{Issuer: issuer, ClientProfileId: profile}))
		if err != nil {
			t.Fatal("native begin", err)
		}
		if got.Msg.Configuration == nil || got.Msg.Configuration.ServiceOrigin != "https://native.example" || len(got.Msg.CompletionSecret) != 43 {
			t.Fatal("incomplete native start")
		}
		return got.Msg
	}
	complete := func(start *pb.BeginNativeLoginResponse, request *pb.CompleteNativeLoginRequest) *pb.CompleteNativeLoginResponse {
		t.Helper()
		request.AttemptId, request.CompletionSecret = start.AttemptId, start.CompletionSecret
		req := connect.NewRequest(request)
		req.Header().Set("Lantern-Native-Affinity", start.Affinity)
		got, err := native.CompleteNativeLogin(ctx, req)
		if err != nil {
			t.Fatal("native complete", err)
		}
		if !strings.HasPrefix(got.Msg.Credential, "lnu1_") || got.Msg.Session == nil || got.Msg.Session.CredentialProfile != "native_end_user" || got.Msg.Session.Identity.Subject != "native-user" || got.Msg.Session.Version.CurrentProfile == nil {
			t.Fatal("native issued metadata")
		}
		s := got.Msg.Session
		if s.UserId != nil || s.PersonalPrefix != nil {
			t.Fatal("ordinary login implicitly allocated a legacy user ID")
		}
		if duration := s.ExpiresAt.AsTime().Sub(s.CreatedAt.AsTime()); duration != 8*time.Hour {
			t.Fatal("native absolute lifetime", duration)
		}
		return got.Msg
	}
	inspect := func(credential string) *pb.GetNativeSessionResponse {
		t.Helper()
		var view *pb.GetNativeSessionResponse
		nativeWireAwait(t, ctx, func() error {
			v, e := native.GetNativeSession(ctx, securityWireRequest(credential, &pb.GetNativeSessionRequest{}))
			if e == nil {
				view = v.Msg
			}
			return e
		})
		return view
	}
	googleLogin := func() *pb.CompleteNativeLoginResponse {
		t.Helper()
		return complete(begin(nativeGoogleIssuer, "google"), &pb.CompleteNativeLoginRequest{Provider: &pb.CompleteNativeLoginRequest_Google{Google: &pb.GoogleNativeCredential{IdToken: f.token(t, nativeGoogleIssuer, "fixture.apps.googleusercontent.com", "native-user", "", nil)}}})
	}
	apply := func(change *pb.SecurityChange) {
		nativeWireApply(t, ctx, controls[0], admin, change)
	}

	t.Run("google repeated restored and native RPC", func(t *testing.T) {
		token := f.token(t, nativeGoogleIssuer, "fixture.apps.googleusercontent.com", "native-user", "", nil)
		for range 3 {
			start := begin(nativeGoogleIssuer, "google")
			request := &pb.CompleteNativeLoginRequest{Provider: &pb.CompleteNativeLoginRequest_Google{Google: &pb.GoogleNativeCredential{IdToken: token}}}
			got := complete(start, request)
			if got.Session.AuthTime != nil {
				t.Fatal("unknown auth_time fabricated")
			}
			if _, err := native.CompleteNativeLogin(ctx, connect.NewRequest(request)); connect.CodeOf(err) != connect.CodeUnauthenticated {
				t.Fatal("completed transaction replay", err)
			}
			view := inspect(got.Credential)
			if len(view.Roles) != 1 || view.Roles[0].Id != "wire_native" {
				t.Fatal("native login changed grants")
			}
			if _, err := data.PutVertex(ctx, securityWireRequest(got.Credential, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "orders:native", Value: &pb.Vertex_String_{String_: "native visible"}}})); err != nil {
				t.Fatal("native data RPC", err)
			}
			if _, err := data.GetVertex(ctx, securityWireRequest(got.Credential, &pb.GetVertexRequest{Key: "other:denied"})); connect.CodeOf(err) != connect.CodePermissionDenied {
				t.Fatal("unauthorized native prefix", err)
			}
			before := f.fetches.Load()
			for range 8 {
				if _, err := data.GetVertex(ctx, securityWireRequest(got.Credential, &pb.GetVertexRequest{Key: "orders:native"})); err != nil {
					t.Fatal(err)
				}
			}
			if f.fetches.Load() != before {
				t.Fatal("native hot path fetched provider")
			}
		}
	})
	t.Run("provider profile and existing Principal", func(t *testing.T) {
		for _, tc := range []struct {
			name, subject string
			mutate        func(map[string]any)
		}{{"unknown", "unknown", nil}, {"wrong audience", "native-user", func(c map[string]any) { c["aud"] = "other" }}, {"bare issuer", "native-user", func(c map[string]any) { c["iss"] = "accounts.google.com" }}, {"expired", "native-user", func(c map[string]any) { c["exp"] = time.Now().Add(-time.Minute).Unix() }}} {
			t.Run(tc.name, func(t *testing.T) {
				start := begin(nativeGoogleIssuer, "google")
				token := f.token(t, nativeGoogleIssuer, "fixture.apps.googleusercontent.com", tc.subject, "", tc.mutate)
				_, err := native.CompleteNativeLogin(ctx, connect.NewRequest(&pb.CompleteNativeLoginRequest{AttemptId: start.AttemptId, CompletionSecret: start.CompletionSecret, Provider: &pb.CompleteNativeLoginRequest_Google{Google: &pb.GoogleNativeCredential{IdToken: token}}}))
				if connect.CodeOf(err) != connect.CodeUnauthenticated {
					t.Fatal("invalid provider accepted", err)
				}
			})
		}

		if _, err := data.GetVertex(ctx, securityWireRequest(f.token(t, nativeGoogleIssuer, "fixture.apps.googleusercontent.com", "native-user", "", nil), &pb.GetVertexRequest{Key: "orders:native"})); connect.CodeOf(err) != connect.CodeUnauthenticated {
			t.Fatal("provider token became API token", err)
		}
	})
	t.Run("Apple native and Android callback", func(t *testing.T) {
		for _, profile := range []string{"apple_ios", "apple_web"} {
			t.Run(profile, func(t *testing.T) {
				start := begin(nativeAppleIssuer, profile)
				apple := f.apple(t, start, false)
				if profile == "apple_web" {
					values := url.Values{"code": {apple.AuthorizationCode}, "id_token": {apple.IdentityToken}, "state": {apple.State}}
					callback := func() *http.Response {
						req, e := http.NewRequestWithContext(ctx, http.MethodPost, servers[0].URL+"/auth/native/apple/callback/"+profile, strings.NewReader(values.Encode()))
						if e != nil {
							t.Fatal(e)
						}
						req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
						c := &http.Client{Transport: transport.Transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
						res, e := c.Do(req)
						if e != nil {
							t.Fatal(e)
						}
						_, _ = io.Copy(io.Discard, res.Body)
						_ = res.Body.Close()
						return res
					}
					response := callback()
					if response.StatusCode != http.StatusSeeOther || !strings.Contains(response.Header.Get("Location"), "scheme=signinwithapple") || strings.Contains(response.Header.Get("Location"), start.CompletionSecret) {
						t.Fatal("Android callback contract", response.StatusCode)
					}
					if callback().StatusCode == http.StatusSeeOther {
						t.Fatal("callback replay")
					}
				}
				before := f.exchanges.Load()
				request := &pb.CompleteNativeLoginRequest{Provider: &pb.CompleteNativeLoginRequest_Apple{Apple: apple}}
				got := complete(start, request)
				if f.exchanges.Load() != before+1 || got.Session.AuthTime == nil || time.Since(got.Session.AuthTime.AsTime()) < 50*time.Minute {
					t.Fatal("Apple exchange/freshness semantics")
				}
				_ = inspect(got.Credential)
				if _, err := native.CompleteNativeLogin(ctx, connect.NewRequest(request)); connect.CodeOf(err) != connect.CodeUnauthenticated || f.exchanges.Load() != before+1 {
					t.Fatal("Apple code replay", err)
				}
			})
		}
	})
	t.Run("Apple response loss never retries code", func(t *testing.T) {
		start := begin(nativeAppleIssuer, "apple_ios")
		request := &pb.CompleteNativeLoginRequest{AttemptId: start.AttemptId, CompletionSecret: start.CompletionSecret, Provider: &pb.CompleteNativeLoginRequest_Apple{Apple: f.apple(t, start, true)}}
		before := f.exchanges.Load()
		if _, err := native.CompleteNativeLogin(ctx, connect.NewRequest(request)); connect.CodeOf(err) != connect.CodeUnavailable {
			t.Fatal("exchange response loss", err)
		}
		if _, err := native.CompleteNativeLogin(ctx, connect.NewRequest(request)); connect.CodeOf(err) != connect.CodeUnauthenticated || f.exchanges.Load() != before+1 {
			t.Fatal("uncertain exchange retried", err)
		}
	})
	t.Run("issued response loss leaves no replay or credential recovery", func(t *testing.T) {
		start := begin(nativeGoogleIssuer, "google")
		request := &pb.CompleteNativeLoginRequest{AttemptId: start.AttemptId, CompletionSecret: start.CompletionSecret, Provider: &pb.CompleteNativeLoginRequest_Google{Google: &pb.GoogleNativeCredential{IdToken: f.token(t, nativeGoogleIssuer, "fixture.apps.googleusercontent.com", "native-user", "", nil)}}}
		var issued pb.CompleteNativeLoginResponse
		calls := 0
		loss := &http.Client{Transport: currentWireTransport{closeIdle: func() {}, roundTrip: func(r *http.Request) (*http.Response, error) {
			calls++
			response, err := transport.Transport.RoundTrip(r)
			if err != nil {
				return nil, err
			}
			body, err := io.ReadAll(response.Body)
			_ = response.Body.Close()
			if err != nil || response.StatusCode != http.StatusOK || proto.Unmarshal(body, &issued) != nil || issued.Credential == "" {
				t.Error("response loss fixture did not observe durable issuance")
			}
			return nil, io.ErrUnexpectedEOF
		}}}
		lossy := graphv1connect.NewLanternNativeAuthServiceClient(loss, servers[0].URL)
		if _, err := lossy.CompleteNativeLogin(ctx, connect.NewRequest(request)); err == nil || calls != 1 {
			t.Fatal("lost issuance response retried or claimed success", calls)
		}
		// Only the loss fixture saw the response. The client has no recovery API.
		_ = inspect(issued.Credential)
		if _, err := native.CompleteNativeLogin(ctx, connect.NewRequest(request)); connect.CodeOf(err) != connect.CodeUnauthenticated {
			t.Fatal("lost issuance resurrected transaction", err)
		}
	})
	t.Run("concurrent Apple completion issues once", func(t *testing.T) {
		start := begin(nativeAppleIssuer, "apple_ios")
		apple := f.apple(t, start, false)
		before := f.exchanges.Load()
		type completionResult struct {
			response *connect.Response[pb.CompleteNativeLoginResponse]
			err      error
		}
		results := make(chan completionResult, 2)
		release := make(chan struct{})
		for range 2 {
			go func() {
				<-release
				req := connect.NewRequest(&pb.CompleteNativeLoginRequest{AttemptId: start.AttemptId, CompletionSecret: start.CompletionSecret, Provider: &pb.CompleteNativeLoginRequest_Apple{Apple: proto.Clone(apple).(*pb.AppleNativeCredential)}})
				req.Header().Set("Lantern-Native-Affinity", start.Affinity)
				r, e := native.CompleteNativeLogin(ctx, req)
				results <- completionResult{r, e}
			}()
		}
		close(release)
		successes := 0
		for range 2 {
			result := <-results
			if result.err == nil {
				successes++
				if result.response.Msg.Credential == "" {
					t.Fatal("success without credential")
				}
			} else if connect.CodeOf(result.err) != connect.CodeUnauthenticated {
				t.Fatal("unexpected concurrent failure", result.err)
			}
		}
		if successes != 1 || f.exchanges.Load() != before+1 {
			t.Fatal("completion or provider exchange repeated", successes)
		}
	})
	t.Run("native logout retained status", func(t *testing.T) {
		start := begin(nativeGoogleIssuer, "google")
		got := complete(start, &pb.CompleteNativeLoginRequest{Provider: &pb.CompleteNativeLoginRequest_Google{Google: &pb.GoogleNativeCredential{IdToken: f.token(t, nativeGoogleIssuer, "fixture.apps.googleusercontent.com", "native-user", "", nil)}}})
		_ = inspect(got.Credential)
		prepared, err := native.PrepareNativeLogout(ctx, securityWireRequest(got.Credential, &pb.PrepareNativeLogoutRequest{}))
		if err != nil {
			t.Fatal(err)
		}
		review := proto.Clone(prepared.Msg.Review).(*pb.CurrentSessionRevocationReview)
		if review == nil || review.ChangeId == nil || len(review.IntentDigest) != 32 {
			t.Fatal("logout recovery identity absent")
		}
		calls := 0
		loss := &http.Client{Transport: currentWireTransport{closeIdle: func() {}, roundTrip: func(r *http.Request) (*http.Response, error) {
			calls++
			response, err := transport.Transport.RoundTrip(r)
			if err != nil {
				return nil, err
			}
			raw, err := io.ReadAll(response.Body)
			_ = response.Body.Close()
			var applied pb.ApplyNativeLogoutResponse
			if err != nil || response.StatusCode != http.StatusOK || proto.Unmarshal(raw, &applied) != nil || !applied.ClearLocalSession {
				t.Error("loss must occur after actual logout output")
			}
			return nil, io.ErrUnexpectedEOF
		}}}
		lossy := graphv1connect.NewLanternNativeAuthServiceClient(loss, servers[0].URL)
		if _, err := lossy.ApplyNativeLogout(ctx, securityWireRequest(got.Credential, &pb.ApplyNativeLogoutRequest{Review: review})); err == nil || calls != 1 {
			t.Fatal("lost logout response retried or claimed success", calls)
		}
		nativeWireAwait(t, ctx, func() error {
			_, err := native.GetNativeSession(ctx, securityWireRequest(got.Credential, &pb.GetNativeSessionRequest{}))
			if connect.CodeOf(err) == connect.CodeUnauthenticated {
				return nil
			}
			return errors.New("revoked native credential still usable")
		})
		replacement := googleLogin()
		_ = inspect(replacement.Credential)
		nativeWireAwait(t, ctx, func() error {
			status, err := controls[0].GetSecurityChangeStatus(ctx, securityWireRequest(replacement.Credential, &pb.GetSecurityChangeStatusRequest{CurrentProfile: review.Profile, CurrentChangeId: review.ChangeId, CurrentIntentDigest: review.IntentDigest}))
			if err != nil {
				return err
			}
			if !proto.Equal(status.Msg.GetCurrentResult().GetChangeId(), review.ChangeId) || !bytes.Equal(status.Msg.GetCurrentResult().GetIntentDigest(), review.IntentDigest) {
				return errors.New("status identity changed")
			}
			if status.Msg.GetCurrentResult().GetOriginal().GetDisposition() != pb.CurrentSecurityDisposition_CURRENT_SECURITY_DISPOSITION_APPLIED {
				return errors.New("logout outcome unavailable")
			}
			return nil
		})
		if calls != 1 {
			t.Fatal("status recovery replayed logout")
		}
	})
	t.Run("current read withdrawal suspension and active stream withdrawal", func(t *testing.T) {
		got := googleLogin()
		initial := inspect(got.Credential)
		role := proto.Clone(initial.Roles[0]).(*pb.SecurityRole)
		denied := proto.Clone(role).(*pb.SecurityRole)
		denied.Rules = nil
		apply(&pb.SecurityChange{Operation: &pb.SecurityChange_PutRole{PutRole: denied}})
		fresh := inspect(got.Credential)
		if proto.Equal(initial.Session.Version.CurrentCut, fresh.Session.Version.CurrentCut) {
			t.Fatal("native inspection cached prior policy")
		}
		if _, err := data.GetVertex(ctx, securityWireRequest(got.Credential, &pb.GetVertexRequest{Key: "orders:native"})); connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Fatal("current native read withdrawal ignored", err)
		}
		apply(&pb.SecurityChange{Operation: &pb.SecurityChange_PutRole{PutRole: role}})
		_ = inspect(got.Credential)
		identity := got.Session.Identity
		apply(&pb.SecurityChange{Operation: &pb.SecurityChange_PutUser{PutUser: &pb.SecurityUserStateChange{Identity: identity, State: pb.SecurityPrincipalState_SECURITY_PRINCIPAL_STATE_SUSPENDED}}})
		nativeWireAwait(t, ctx, func() error {
			_, err := native.GetNativeSession(ctx, securityWireRequest(got.Credential, &pb.GetNativeSessionRequest{}))
			if connect.CodeOf(err) == connect.CodeUnauthenticated {
				return nil
			}
			return errors.New("suspended native session remained usable")
		})
		apply(&pb.SecurityChange{Operation: &pb.SecurityChange_PutUser{PutUser: &pb.SecurityUserStateChange{Identity: identity, State: pb.SecurityPrincipalState_SECURITY_PRINCIPAL_STATE_ACTIVE}}})
		got = googleLogin()
		_ = inspect(got.Credential)
		change := &pb.SecurityChange{Operation: &pb.SecurityChange_DeleteAssignment{DeleteAssignment: &pb.SecurityRoleAssignment{Identity: identity, RoleId: "wire_native"}}}
		currentWireRevokeActiveExport(t, ctx, transport, servers[0].URL, controls[0], admin, got.Credential, change, exportBoundary)
		_ = inspect(got.Credential)
		if _, err := data.GetVertex(ctx, securityWireRequest(got.Credential, &pb.GetVertexRequest{Key: "orders:native"})); connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Fatal("withdrawn native assignment remained usable", err)
		}
	})
}

func runNativeFixtureServing(t *testing.T, ctx context.Context, f *nativeLoginWireFixture, native graphv1connect.LanternNativeAuthServiceClient, data graphv1connect.LanternServiceClient, control graphv1connect.LanternSecurityServiceClient, admin string, transport *http.Client, endpoint string, options *nativeFixtureServingOptions) {
	t.Helper()
	ready := func() {
		nativeWireAwait(t, ctx, func() error {
			_, err := control.GetCurrentPrincipal(ctx, securityWireRequest(admin, &pb.GetCurrentPrincipalRequest{}))
			return err
		})
	}
	var issued [2]*pb.CompleteNativeLoginResponse
	var verified [2]*pb.GetNativeSessionResponse
	for i, subject := range []string{"native-user", "registration-legacy"} {
		// Same public Begin/Prepare/Apply path as the registration gate, not
		// preassigned UIDs or relabeled machine bindings.
		ready()
		start, err := native.BeginNativeRegistration(ctx, connect.NewRequest(&pb.BeginNativeRegistrationRequest{Issuer: nativeGoogleIssuer, ClientProfileId: "google"}))
		if err != nil || start.Msg.GetAttempt().GetConfiguration().GetServiceOrigin() != options.Origin {
			t.Fatal("native fixture registration begin/origin", err)
		}
		attempt := start.Msg.Attempt
		request := connect.NewRequest(&pb.PrepareNativeRegistrationRequest{AttemptId: attempt.AttemptId, CompletionSecret: attempt.CompletionSecret, Provider: &pb.PrepareNativeRegistrationRequest_Google{Google: &pb.GoogleNativeCredential{IdToken: f.token(t, nativeGoogleIssuer, "fixture.apps.googleusercontent.com", subject, "", nil)}}})
		request.Header().Set("Lantern-Native-Affinity", attempt.Affinity)
		prepared, err := native.PrepareNativeRegistration(ctx, request)
		if err != nil || len(prepared.Msg.GetProof()) != 43 || len(prepared.Msg.GetReview().GetUserId()) != 32 || prepared.Msg.GetReview().GetActor().GetSubject() != subject {
			t.Fatal("native fixture public registration prepare", err)
		}
		apply := connect.NewRequest(&pb.ApplyNativeRegistrationRequest{Review: prepared.Msg.Review, Proof: prepared.Msg.Proof})
		apply.Header().Set("Lantern-Native-Affinity", prepared.Msg.Affinity)
		enrolled, err := native.ApplyNativeRegistration(ctx, apply)
		if err != nil || enrolled.Msg.GetCurrentResult().GetOriginal().GetDisposition() != pb.CurrentSecurityDisposition_CURRENT_SECURITY_DISPOSITION_APPLIED || enrolled.Msg.GetSession().GetUserId() != prepared.Msg.Review.UserId {
			t.Fatal("native fixture public registration not applied", err)
		}
		ready()
		login, err := native.BeginNativeLogin(ctx, connect.NewRequest(&pb.BeginNativeLoginRequest{Issuer: nativeGoogleIssuer, ClientProfileId: "google"}))
		if err != nil || login.Msg.GetConfiguration().GetServiceOrigin() != options.Origin {
			t.Fatal("native fixture login begin/origin", err)
		}
		completion := connect.NewRequest(&pb.CompleteNativeLoginRequest{AttemptId: login.Msg.AttemptId, CompletionSecret: login.Msg.CompletionSecret, Provider: &pb.CompleteNativeLoginRequest_Google{Google: &pb.GoogleNativeCredential{IdToken: f.token(t, nativeGoogleIssuer, "fixture.apps.googleusercontent.com", subject, "", nil)}}})
		completion.Header().Set("Lantern-Native-Affinity", login.Msg.Affinity)
		result, err := native.CompleteNativeLogin(ctx, completion)
		if err != nil || !strings.HasPrefix(result.Msg.GetCredential(), "lnu1_") || result.Msg.GetSession().GetUserId() != prepared.Msg.Review.UserId {
			t.Fatal("native fixture registered login credential unavailable", err)
		}
		issued[i] = result.Msg
		nativeWireAwait(t, ctx, func() error {
			view, err := native.GetNativeSession(ctx, securityWireRequest(result.Msg.Credential, &pb.GetNativeSessionRequest{}))
			if err == nil {
				verified[i] = view.Msg
			}
			return err
		})
		session := verified[i].GetSession()
		if session.GetIdentity().GetIssuer() != nativeGoogleIssuer || session.GetIdentity().GetSubject() != subject || session.GetUserId() != prepared.Msg.Review.UserId || session.GetPersonalPrefix() != "users:"+session.GetUserId()+":" {
			t.Fatal("native fixture installed identity mismatch")
		}
		key := options.Prefix + "native-fixture-check"
		if _, err := data.PutVertex(ctx, securityWireRequest(result.Msg.Credential, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: "synthetic fixture"}}})); err != nil {
			t.Fatal("native fixture orders write", err)
		}
		if _, err := data.GetVertex(ctx, securityWireRequest(result.Msg.Credential, &pb.GetVertexRequest{Key: key})); err != nil {
			t.Fatal("native fixture orders read", err)
		}
		if _, err := data.Illuminate(ctx, securityWireRequest(result.Msg.Credential, &pb.IlluminateRequest{Seed: key, VertexPrefix: options.Prefix, Params: &pb.IlluminateRequest_Bfs{Bfs: &pb.BfsParams{Step: 1, FanOut: 2}}})); err != nil {
			t.Fatal("native fixture scoped Query", err)
		}
		capability, err := data.GetReceiptCapability(ctx, securityWireRequest(result.Msg.Credential, &pb.GetReceiptCapabilityRequest{}))
		if err != nil || !capability.Msg.GetEnabled() {
			t.Fatal("native fixture receipt capability unavailable", err)
		}
		streamCtx, stopStream := context.WithTimeout(ctx, 5*time.Second)
		stream, err := graphv1connect.NewLanternChangeServiceClient(transport, endpoint).WatchChanges(streamCtx, securityWireRequest(result.Msg.Credential, &pb.WatchChangesRequest{Prefix: options.Prefix, Bootstrap: true, Projection: pb.ChangeProjection_CHANGE_PROJECTION_VALUE}))
		if err != nil {
			stopStream()
			t.Fatal("native fixture scoped WatchChanges", err)
		}
		if !stream.Receive() || !stream.Msg().Bootstrap || len(stream.Msg().Cursor) == 0 {
			stopStream()
			_ = stream.Close()
			t.Fatal("native fixture scoped WatchChanges bootstrap unavailable")
		}
		stopStream()
		_ = stream.Close()
		if _, err := data.DeleteVertex(ctx, securityWireRequest(result.Msg.Credential, &pb.DeleteVertexRequest{Key: key})); err != nil {
			t.Fatal("native fixture orders delete", err)
		}
		if _, err := data.GetVertex(ctx, securityWireRequest(result.Msg.Credential, &pb.GetVertexRequest{Key: "other:native-fixture-denied"})); connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Fatal("native fixture escaped orders/personal grants", err)
		}
	}
	if err := writeNativeFixtureServingExport(options, issued, verified); err != nil {
		t.Fatal(err)
	}
	t.Logf("native_fixture_ready schema=%d accounts=2", options.schema())
	reason, err := waitNativeFixtureServing(ctx, filepath.Join(options.ExportDir, "release"), options.Lifetime, func() error {
		healthCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		for i := range issued {
			view, err := native.GetNativeSession(healthCtx, securityWireRequest(issued[i].Credential, &pb.GetNativeSessionRequest{}))
			if err != nil {
				return errors.Join(errors.New("native fixture current session guard failed while serving"), err)
			}
			if !proto.Equal(view.Msg.GetSession().GetIdentity(), verified[i].Session.Identity) || view.Msg.GetSession().GetUserId() != verified[i].Session.GetUserId() || view.Msg.GetSession().GetPersonalPrefix() != verified[i].Session.GetPersonalPrefix() {
				return errors.New("native fixture registered identity changed while serving")
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal("native serving owner lifetime", err)
	}
	if options.TimeSource == "controlled-source" {
		t.Logf("native_fixture_stopped reason=%s stopped_at=%s", reason, time.Now().UTC().Format(time.RFC3339Nano))
	} else {
		t.Log("native_fixture_stopped reason=" + reason)
	}
}
