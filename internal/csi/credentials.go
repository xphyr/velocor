package csi

// Optional host authentication (chart value chap.enabled, off by default). One CHAP user and
// secret serve the whole cluster: the controller sets them on every node's initiator group, and
// the node plugin logs in with them, over iSCSI with CHAP and over NVMe/TCP with DH-HMAC-CHAP
// keys derived from the same secrets. A mutual user and secret make the appliance prove itself
// too (bidirectional for NVMe). Without them, nodes get in by their initiator names as before.
//
// Credentials only change on a node's group while the node has no Velocor volumes attached:
// connected sessions would keep working, but couldn't reconnect (after an appliance restart, say)
// with the settings they were logged in with. A node that still has volumes attached gets an
// error asking to drain it instead.

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"slices"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/velocor/velocor/internal/chap"
	"github.com/velocor/velocor/internal/store"
)

// The environment the chart sets from its CHAP Secret (in the controller and the node plugin).
const (
	EnvCHAPUser         = "VELOCOR_CHAP_USER"
	EnvCHAPSecret       = "VELOCOR_CHAP_SECRET"
	EnvCHAPMutualUser   = "VELOCOR_CHAP_MUTUAL_USER"
	EnvCHAPMutualSecret = "VELOCOR_CHAP_MUTUAL_SECRET"
)

// CredentialsFromEnv returns the credentials the chart configured; none when CHAP is off.
func CredentialsFromEnv() (chap.Credentials, error) {
	return NodeCredentials(os.Getenv(EnvCHAPUser), os.Getenv(EnvCHAPSecret), os.Getenv(EnvCHAPMutualUser), os.Getenv(EnvCHAPMutualSecret))
}

// NodeCredentials completes CHAP credentials with the NVMe keys derived from their secrets.
func NodeCredentials(user, secret, mutualUser, mutualSecret string) (chap.Credentials, error) {
	c := chap.Credentials{User: user, Secret: secret, MutualUser: mutualUser, MutualSecret: mutualSecret}
	if c.Secret != "" {
		c.NVMeKey = chap.DeriveNVMeKey(c.Secret, "host")
	}
	if c.MutualSecret != "" {
		c.NVMeCtrlKey = chap.DeriveNVMeKey(c.MutualSecret, "ctrl")
	}
	if err := c.Validate(); err != nil {
		return chap.Credentials{}, fmt.Errorf("CHAP settings (%s etc.): %w", EnvCHAPUser, err)
	}
	return c, nil
}

// SetCredentials sets the credentials the controller gives the nodes' initiator groups.
func (s *ControllerServer) SetCredentials(c chap.Credentials) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.auth = c
}

func (s *ControllerServer) credentials() chap.Credentials {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.auth
}

// credentialsTag identifies a set of credentials without revealing them: an HMAC under the
// secrets, which the driver stores on the groups it sets them on. The API never returns a
// secret, so this is how a changed one is noticed. Empty for none.
func credentialsTag(c chap.Credentials) string {
	if c.Empty() {
		return ""
	}
	m := hmac.New(sha256.New, []byte(c.Secret+"\x00"+c.MutualSecret))
	m.Write([]byte("velocor-csi credentials\x00" + c.User + "\x00" + c.MutualUser))
	return "csi-v1:" + hex.EncodeToString(m.Sum(nil)[:12])
}

// authMatches compares a group's authentication settings, as the API shows them (names, whether
// NVMe keys are set, the tag; never the secrets), with the driver's.
func authMatches(g *store.InitiatorGroup, c chap.Credentials) bool {
	return g.CHAPUser == c.User && g.MutualCHAPUser == c.MutualUser && g.NVMeAuth == (c.NVMeKey != "") &&
		g.CredentialsTag == credentialsTag(c)
}

// ensureGroupAuth gives a node's group the driver's credentials, or takes them away, while the
// node has no export: one attached with other settings would be cut off at its next reconnect.
// The caller holds the node's lock.
func (s *ControllerServer) ensureGroupAuth(ctx context.Context, nodeID string, g *store.InitiatorGroup) error {
	want := s.credentials()
	if authMatches(g, want) {
		return nil
	}
	n, err := s.nodeExports(ctx, nodeID)
	if err != nil {
		return err
	}
	if n > 0 {
		return status.Errorf(codes.FailedPrecondition, "node %s has %d Velocor volume(s) attached with other authentication settings (CHAP user %q, NVMe keys %t; the driver's: %q, %t, or a changed secret), "+
			"which would be cut off when they next reconnect; drain the node so that its volumes detach, and it takes the new settings",
			nodeID, n, g.CHAPUser, g.NVMeAuth, want.User, want.NVMeKey != "")
	}
	return s.client.SetInitiatorGroupCredentials(ctx, g.ID, want, credentialsTag(want))
}

// nodeExports counts the exports a node is in (its own and shared ones).
func (s *ControllerServer) nodeExports(ctx context.Context, nodeID string) (int, error) {
	exports, err := s.client.ListExports(ctx)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, e := range exports {
		if e.NodeID == nodeID || (e.Shared && slices.Contains(e.NodeIDs, nodeID)) {
			n++
		}
	}
	return n, nil
}
