package server

// Initiator groups: who may reach an export, and (optionally) the credentials they must log in
// with. Authentication is never required: a group without credentials admits its initiators by
// name, as before. Secrets are write-only: the API says whether one is set, never what it is.

import (
	"fmt"
	"net/http"
	"slices"

	"github.com/velocor/velocor/internal/chap"
	"github.com/velocor/velocor/internal/dataplane"
	"github.com/velocor/velocor/internal/store"
)

// initiatorGroupView is a group as the API shows it: sealed secrets left out, flags saying
// which are set instead.
type initiatorGroupView struct {
	*store.InitiatorGroup
	// The sealed values, shadowed (and so never encoded).
	CHAPSecretEncrypted       []byte `json:"chap_secret_encrypted,omitempty"`
	MutualCHAPSecretEncrypted []byte `json:"mutual_chap_secret_encrypted,omitempty"`
	NVMeKeyEncrypted          []byte `json:"nvme_dhchap_key_encrypted,omitempty"`
	NVMeCtrlKeyEncrypted      []byte `json:"nvme_dhchap_ctrl_key_encrypted,omitempty"`

	CHAPSecretSet       bool `json:"chap_secret_set"`
	MutualCHAPSecretSet bool `json:"mutual_chap_secret_set"`
	NVMeKeySet          bool `json:"nvme_dhchap_key_set"`
	NVMeCtrlKeySet      bool `json:"nvme_dhchap_ctrl_key_set"`
	// SecretsMissing: credentials are named but their secrets must be set again (a group
	// restored from a pool's metadata copy).
	SecretsMissing bool `json:"secrets_missing,omitempty"`
}

func groupView(g *store.InitiatorGroup) initiatorGroupView {
	return initiatorGroupView{
		InitiatorGroup:      g,
		CHAPSecretSet:       g.CHAPSecretEncrypted != nil,
		MutualCHAPSecretSet: g.MutualCHAPSecretEncrypted != nil,
		NVMeKeySet:          g.NVMeKeyEncrypted != nil,
		NVMeCtrlKeySet:      g.NVMeCtrlKeyEncrypted != nil,
		SecretsMissing:      g.MissingSecrets(),
	}
}

// credentialsRequest is the optional authentication part of a create or update. The iSCSI part
// (the four chap fields) and the NVMe part (the two keys) are each replaced as a whole when any of
// their fields is given, and kept otherwise; an empty chap_user / nvme_dhchap_key turns that
// part off.
type credentialsRequest struct {
	CHAPUser         *string `json:"chap_user"`
	CHAPSecret       *string `json:"chap_secret"`
	MutualCHAPUser   *string `json:"mutual_chap_user"`
	MutualCHAPSecret *string `json:"mutual_chap_secret"`
	NVMeKey          *string `json:"nvme_dhchap_key"`
	NVMeCtrlKey      *string `json:"nvme_dhchap_ctrl_key"`
	// CredentialsTag: the client's own note of what it set (not a secret; credentials_tag).
	CredentialsTag *string `json:"credentials_tag"`
}

func (c credentialsRequest) iscsi() bool {
	return c.CHAPUser != nil || c.CHAPSecret != nil || c.MutualCHAPUser != nil || c.MutualCHAPSecret != nil
}

func (c credentialsRequest) nvme() bool { return c.NVMeKey != nil || c.NVMeCtrlKey != nil }

// apply validates the parts given and seals them into g.
func (s *Server) applyCredentials(g *store.InitiatorGroup, req credentialsRequest) error {
	v := func(p *string) string {
		if p == nil {
			return ""
		}
		return *p
	}
	c := chap.Credentials{
		User: v(req.CHAPUser), Secret: v(req.CHAPSecret), MutualUser: v(req.MutualCHAPUser), MutualSecret: v(req.MutualCHAPSecret),
		NVMeKey: v(req.NVMeKey), NVMeCtrlKey: v(req.NVMeCtrlKey),
	}
	if err := c.Validate(); err != nil {
		return fmt.Errorf("%w: %v", store.ErrInvalidArgument, err)
	}
	if req.iscsi() {
		if err := dataplane.SealCHAP(s.secrets, g, c); err != nil {
			return err
		}
	}
	if req.nvme() {
		if err := dataplane.SealNVMeKeys(s.secrets, g, c); err != nil {
			return err
		}
	}
	if req.CredentialsTag != nil {
		if len(*req.CredentialsTag) > 128 {
			return fmt.Errorf("%w: credentials_tag is longer than 128 characters", store.ErrInvalidArgument)
		}
		g.CredentialsTag = *req.CredentialsTag
	}
	return nil
}

// checkNVMeHosts refuses a group that shares a host NQN with another group when either has NVMe
// keys: nvmet keeps keys per host, for every subsystem, so the host would have to authenticate
// everywhere or nowhere. (iSCSI CHAP is per target and initiator, so IQNs may be shared.)
func (s *Server) checkNVMeHosts(g *store.InitiatorGroup) error { return checkNVMeHostsIn(s.store, g) }

// checkNVMeHostsIn is checkNVMeHosts against st (a store with a pending change applied).
func checkNVMeHostsIn(st store.Store, g *store.InitiatorGroup) error {
	mine, err := dataplane.ResolveGroup(st, g)
	if err != nil {
		return fmt.Errorf("%w: %v", store.ErrInvalidArgument, err)
	}
	if len(mine.HostNQNs) == 0 {
		return nil
	}
	groups, err := st.ListInitiatorGroups()
	if err != nil {
		return err
	}
	for _, o := range groups {
		if o.ID == g.ID || (!o.NVMeAuth && !g.NVMeAuth) {
			continue
		}
		theirs, err := dataplane.ResolveGroup(st, o)
		if err != nil {
			continue // a dangling host there is reported where that group is used
		}
		for _, nqn := range mine.HostNQNs {
			if slices.Contains(theirs.HostNQNs, nqn) {
				return fmt.Errorf("%w: host %s is also in initiator group %s, and one of the two has NVMe keys; "+
					"NVMe keys belong to a host, so a host with keys can be in one group only", store.ErrInvalidArgument, nqn, o.Name)
			}
		}
	}
	return nil
}

func (s *Server) handleListInitiatorGroups(w http.ResponseWriter, _ *http.Request) {
	groups, err := s.store.ListInitiatorGroups()
	if err != nil {
		writeError(w, err)
		return
	}
	out := make([]initiatorGroupView, 0, len(groups))
	for _, g := range groups {
		out = append(out, groupView(g))
	}
	writeJSON(w, http.StatusOK, map[string]any{"initiator_groups": out})
}

func (s *Server) handleGetInitiatorGroup(w http.ResponseWriter, r *http.Request) {
	group, err := s.store.GetInitiatorGroup(r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"initiator_group": groupView(group)})
}

func (s *Server) handleCreateInitiatorGroup(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name          string   `json:"name"`
		HostIDs       []string `json:"host_ids"`
		HostNQNs      []string `json:"host_nqns"`
		InitiatorIQNs []string `json:"initiator_iqns"`
		AllowedCIDRs  []string `json:"allowed_cidrs"`
		credentialsRequest
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, err)
		return
	}
	if err := validateInitiators(req.HostNQNs, req.InitiatorIQNs); err != nil {
		writeError(w, err)
		return
	}
	group := &store.InitiatorGroup{
		ID:            newResourceID("ig"),
		Name:          req.Name,
		HostIDs:       req.HostIDs,
		HostNQNs:      req.HostNQNs,
		InitiatorIQNs: req.InitiatorIQNs,
		AllowedCIDRs:  req.AllowedCIDRs,
	}
	if err := s.applyCredentials(group, req.credentialsRequest); err != nil {
		writeError(w, err)
		return
	}
	if err := s.checkNVMeHosts(group); err != nil {
		writeError(w, err)
		return
	}
	if err := s.store.CreateInitiatorGroup(group); err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"initiator_group": groupView(group)})
}
