package matrix

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/id"
)

// grant is access to one SFU: its URL and a LiveKit access token.
type grant struct {
	url, jwt string
}

// member is who a token is for: Sorana's own membership in the call.
type tokenMember struct {
	room     id.RoomID
	slot     string // as written on the wire
	memberID string
}

// homeserver paths of MSC4195, stable then unstable.
var (
	getTokenPaths = [][]any{
		{"v1", "rtc", "livekit", "get_token"},
		{"unstable", "io.element.msc4195", "rtc", "livekit", "get_token"},
	}
	delegatePaths = [][]any{
		{"v1", "rtc", "livekit", "delegate_delayed_leave"},
		{"unstable", "io.element.msc4195", "rtc", "livekit", "delegate_delayed_leave"},
	}
	transportsPaths = [][]any{
		{"v1", "rtc", "transports"},
		{"unstable", "org.matrix.msc4143", "rtc", "transports"},
	}
)

// unsupported reports whether err says the endpoint does not exist.
func unsupported(err error) bool {
	var he mautrix.HTTPError
	if errors.As(err, &he) && (he.IsStatus(http.StatusNotFound) || he.IsStatus(http.StatusMethodNotAllowed)) {
		return true
	}
	return errors.Is(err, mautrix.MUnrecognized)
}

// hsPost POSTs body to the first of paths the homeserver supports.
func hsPost(ctx context.Context, cli *mautrix.Client, paths [][]any, body, resp any) error {
	var err error
	for _, p := range paths {
		_, err = cli.MakeFullRequest(ctx, mautrix.FullRequest{
			Method: http.MethodPost, URL: cli.BuildClientURL(p...), RequestJSON: body, ResponseJSON: resp,
			SensitiveContent: true, MaxAttempts: 1,
		})
		if err == nil || !unsupported(err) {
			return err
		}
	}
	return err
}

// ownTransports lists the transports the homeserver offers for Sorana's
// own media; none if it offers none.
func ownTransports(ctx context.Context, cli *mautrix.Client) []focus {
	for _, p := range transportsPaths {
		// The stable endpoint answers "transports", the unstable one
		// "rtc_transports".
		var resp struct {
			Transports    []focus `json:"transports"`
			RTCTransports []focus `json:"rtc_transports"`
		}
		_, err := cli.MakeFullRequest(ctx, mautrix.FullRequest{
			Method: http.MethodGet, URL: cli.BuildClientURL(p...), ResponseJSON: &resp, MaxAttempts: 1,
		})
		if err == nil {
			var out []focus
			for _, f := range append(resp.Transports, resp.RTCTransports...) {
				if f.usable() {
					out = append(out, f)
				}
			}
			return out
		}
		if !unsupported(err) {
			return nil
		}
	}
	return nil
}

// fetchGrant gets a token for f. An MSC4195 transport's token comes from
// Sorana's homeserver; a legacy transport's from its JWT service, with an
// OpenID token, falling back to the service's older /sfu/get. Unless f
// is the homeserver's own (trusted), the URLs it names pass the guard.
func (a *Adapter) fetchGrant(ctx context.Context, f focus, m tokenMember, trusted bool) (grant, error) {
	check := func(raw string) error {
		if trusted {
			return nil
		}
		_, err := a.guard.Check(ctx, raw)
		return err
	}
	if f.URL != "" {
		if err := check(f.URL); err != nil {
			return grant{}, err
		}
		var resp struct {
			JWT string `json:"jwt"`
		}
		err := hsPost(ctx, a.cli, getTokenPaths, map[string]any{
			"url": f.URL, "room_id": m.room, "slot_id": m.slot, "member_id": m.memberID,
		}, &resp)
		if err != nil {
			return grant{}, fmt.Errorf("homeserver get_token: %w", err)
		}
		if resp.JWT == "" {
			return grant{}, errors.New("homeserver get_token: no jwt")
		}
		return grant{url: f.URL, jwt: resp.JWT}, nil
	}
	if err := check(f.ServiceURL); err != nil {
		return grant{}, err
	}
	client := a.guard.Client()
	if trusted {
		client = a.cli.Client
	}
	oid, err := a.cli.RequestOpenIDToken(ctx)
	if err != nil {
		return grant{}, fmt.Errorf("openid token: %w", err)
	}
	openID := map[string]any{
		"access_token": oid.AccessToken, "token_type": oid.TokenType,
		"matrix_server_name": oid.MatrixServerName, "expires_in": oid.ExpiresIn,
	}
	base := strings.TrimSuffix(f.ServiceURL, "/")
	g, status, err := postService(ctx, client, base+"/get_token", map[string]any{
		"room_id": m.room, "slot_id": m.slot, "openid_token": openID,
		"member": map[string]any{"id": m.memberID, "claimed_user_id": a.cli.UserID, "claimed_device_id": a.cli.DeviceID},
	})
	if status == http.StatusNotFound || status == http.StatusMethodNotAllowed {
		g, _, err = postService(ctx, client, base+"/sfu/get", map[string]any{
			"room": m.room, "openid_token": openID, "device_id": a.cli.DeviceID,
		})
	}
	if err != nil {
		return grant{}, err
	}
	if err := check(g.url); err != nil {
		return grant{}, err
	}
	return g, nil
}

// postService POSTs to a JWT service and reads {url, jwt}. The status is
// 0 if no response came.
func postService(ctx context.Context, client *http.Client, url string, body any) (grant, int, error) {
	b, err := json.Marshal(body)
	if err != nil {
		return grant{}, 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(b))
	if err != nil {
		return grant{}, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return grant{}, 0, fmt.Errorf("jwt service: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return grant{}, resp.StatusCode, fmt.Errorf("jwt service: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return grant{}, resp.StatusCode, fmt.Errorf("jwt service: status %d", resp.StatusCode)
	}
	var out struct {
		URL string `json:"url"`
		JWT string `json:"jwt"`
	}
	if err := json.Unmarshal(data, &out); err != nil || out.URL == "" || out.JWT == "" {
		return grant{}, resp.StatusCode, errors.New("jwt service: response without url and jwt")
	}
	return grant{url: out.URL, jwt: out.JWT}, resp.StatusCode, nil
}
