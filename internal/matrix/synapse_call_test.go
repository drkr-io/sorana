package matrix_test

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	soranav1 "drkr.io/sorana/api/sorana/v1"
	"drkr.io/sorana/internal/clock"
	"drkr.io/sorana/internal/config"
	"drkr.io/sorana/internal/matrix"
	"drkr.io/sorana/internal/matrix/matrixtest"
)

// TestSynapseCall answers a call on a real homeserver: a caller account
// opens a DM with the assistant and joins its call in the legacy format;
// Sorana rings, joins the call with its own membership on the caller's
// focus (a local fake JWT service) and leaves once the caller has left.
// No SFU is dialled.
//
// It is opt-in. Run it against a throwaway local Synapse with
//
//	SORANA_TEST_SYNAPSE_URL=http://localhost:8008 \
//	SORANA_TEST_SYNAPSE_USER=@sorana:localhost \
//	SORANA_TEST_SYNAPSE_PASSWORD=... \
//	SORANA_TEST_SYNAPSE_RECOVERY_KEY=... \
//	SORANA_TEST_SYNAPSE_CALLER_USER=@caller:localhost \
//	SORANA_TEST_SYNAPSE_CALLER_PASSWORD=... \
//	go test -run TestSynapseCall ./internal/matrix/
//
// The recovery key is optional when the assistant account has no
// cross-signing yet (see TestSynapseProvision). The test logs out the
// devices it creates and leaves and forgets its room.
func TestSynapseCall(t *testing.T) {
	hsURL := os.Getenv("SORANA_TEST_SYNAPSE_URL")
	user := id.UserID(os.Getenv("SORANA_TEST_SYNAPSE_USER"))
	password := os.Getenv("SORANA_TEST_SYNAPSE_PASSWORD")
	callerUser := id.UserID(os.Getenv("SORANA_TEST_SYNAPSE_CALLER_USER"))
	callerPassword := os.Getenv("SORANA_TEST_SYNAPSE_CALLER_PASSWORD")
	if hsURL == "" || user == "" || password == "" || callerUser == "" || callerPassword == "" {
		t.Skip("set SORANA_TEST_SYNAPSE_URL, _USER, _PASSWORD, _CALLER_USER and _CALLER_PASSWORD (and _RECOVERY_KEY) to run against a local Synapse")
	}
	ctx := context.Background()
	rk := os.Getenv("SORANA_TEST_SYNAPSE_RECOVERY_KEY")
	if rk == "" {
		rk = bootstrapSynapse(t, hsURL, user, password)
	}
	dir := filepath.Join(t.TempDir(), "matrix")
	creds, err := matrix.Provision(ctx, matrix.ProvisionOptions{
		Homeserver: hsURL, UserID: user, DeviceName: "Sorana call test", Login: matrix.Login{Password: password},
		RecoveryKey: func() (string, error) { return rk, nil }, DataDir: dir,
		StorePath: filepath.Join(dir, "crypto.db"), CredentialsPath: filepath.Join(dir, "credentials.json"),
	})
	if err != nil {
		t.Fatal(err)
	}
	self, err := mautrix.NewClient(creds.Homeserver, creds.UserID, creds.AccessToken)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := self.Logout(context.Background()); err != nil {
			t.Errorf("logging out %s: %v", creds.DeviceID, err)
		}
	})

	caller, err := mautrix.NewClient(hsURL, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := caller.Login(ctx, &mautrix.ReqLogin{
		Type:                     mautrix.AuthTypePassword,
		Identifier:               mautrix.UserIdentifier{Type: mautrix.IdentifierTypeUser, User: string(callerUser)},
		Password:                 callerPassword,
		InitialDeviceDisplayName: "Sorana test caller",
		StoreCredentials:         true,
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = caller.Logout(context.Background()) })
	room, err := caller.CreateRoom(ctx, &mautrix.ReqCreateRoom{Preset: "trusted_private_chat", Invite: []id.UserID{user}, IsDirect: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, c := range []*mautrix.Client{self, caller} {
			_, _ = c.LeaveRoom(context.Background(), room.RoomID)
			_, _ = c.ForgetRoom(context.Background(), room.RoomID)
		}
	})
	if _, err := self.JoinRoomByID(ctx, room.RoomID); err != nil {
		t.Fatal(err)
	}

	jwt := matrixtest.NewJWTService(t, "wss://127.0.0.1:7880")
	host := &fakeHost{}
	a, err := matrix.New(matrix.Options{
		Config: &config.Matrix{
			Homeserver: hsURL, UserID: string(user), DataDir: dir,
			AllowUsers: []string{string(callerUser)}, RingTimeout: 30 * time.Second,
			Foci: config.MatrixFoci{PrivateNetworks: []string{"127.0.0.0/8"}},
		},
		Host: host, Clock: clock.Real(), FociRootCAs: jwt.RootCAs(),
		Log: slog.New(slog.NewTextHandler(t.Output(), &slog.HandlerOptions{Level: slog.LevelDebug})),
	})
	if err != nil {
		t.Fatal(err)
	}
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- a.Run(runCtx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Run: %v", err)
		}
	})

	memberType := event.Type{Type: "org.matrix.msc3401.call.member", Class: event.StateEventType}
	callerKey := "_" + string(callerUser) + "_" + string(caller.DeviceID) + "_m.call"
	if _, err := caller.SendStateEvent(ctx, room.RoomID, memberType, callerKey, map[string]any{
		"application": "m.call", "call_id": "", "scope": "m.room", "device_id": caller.DeviceID,
		"membershipID": "caller", "expires": time.Hour / time.Millisecond,
		"focus_active":   map[string]any{"type": "livekit", "focus_selection": "oldest_membership"},
		"foci_preferred": []any{map[string]any{"type": "livekit", "livekit_service_url": jwt.URL, "livekit_alias": string(room.RoomID)}},
	}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the ring", func() bool { return host.ringCount() == 1 })
	host.accept(0)
	waitFor(t, "the attach", func() bool { return host.attachCount() == 1 })
	at, c := host.attach(0)
	if at.Caller != string(callerUser) || at.Metadata["matrix.room_id"] != string(room.RoomID) {
		t.Fatalf("attach = %+v", at)
	}

	ownKey := "_" + string(user) + "_" + string(creds.DeviceID) + "_m.call"
	var own map[string]any
	waitFor(t, "our membership", func() bool {
		own = nil
		return self.StateEvent(ctx, room.RoomID, memberType, ownKey, &own) == nil && len(own) > 0
	})
	if own["device_id"] != string(creds.DeviceID) {
		t.Fatalf("our membership = %v", own)
	}

	if _, err := caller.SendStateEvent(ctx, room.RoomID, memberType, callerKey, map[string]any{}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the call's end", func() bool { return len(c.snapshot().ended) > 0 })
	if r := c.snapshot().ended[0]; r != soranav1.SessionStateReason_SESSION_STATE_REASON_CALL_ENDED {
		t.Fatalf("ended with %v, want CALL_ENDED", r)
	}
	waitFor(t, "our leave", func() bool {
		own = nil
		return self.StateEvent(ctx, room.RoomID, memberType, ownKey, &own) == nil && len(own) == 0
	})
}
