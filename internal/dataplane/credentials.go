package dataplane

import (
	"fmt"

	"github.com/velocor/velocor/internal/chap"
	"github.com/velocor/velocor/internal/secrets"
	"github.com/velocor/velocor/internal/store"
)

// A sealed secret opens only with the context it was sealed with: the group and the field.
func secretContext(groupID, field string) string { return "initiator-group/" + groupID + "/" + field }

// SealCredentials stores c in g: user names in the clear, secrets sealed with box. Parts of c
// left empty are cleared from g.
func SealCredentials(box *secrets.Box, g *store.InitiatorGroup, c chap.Credentials) error {
	if err := SealCHAP(box, g, c); err != nil {
		return err
	}
	return SealNVMeKeys(box, g, c)
}

// SealCHAP stores c's iSCSI part (CHAP, mutual CHAP) in g.
func SealCHAP(box *secrets.Box, g *store.InitiatorGroup, c chap.Credentials) error {
	g.CHAPUser, g.MutualCHAPUser = c.User, c.MutualUser
	if err := seal(box, g, &g.CHAPSecretEncrypted, "chap_secret", c.Secret); err != nil {
		return err
	}
	return seal(box, g, &g.MutualCHAPSecretEncrypted, "mutual_chap_secret", c.MutualSecret)
}

// SealNVMeKeys stores c's NVMe part (DH-HMAC-CHAP keys) in g.
func SealNVMeKeys(box *secrets.Box, g *store.InitiatorGroup, c chap.Credentials) error {
	g.NVMeAuth = c.NVMeKey != ""
	if err := seal(box, g, &g.NVMeKeyEncrypted, "nvme_dhchap_key", c.NVMeKey); err != nil {
		return err
	}
	return seal(box, g, &g.NVMeCtrlKeyEncrypted, "nvme_dhchap_ctrl_key", c.NVMeCtrlKey)
}

func seal(box *secrets.Box, g *store.InitiatorGroup, dst *[]byte, field, plain string) error {
	if plain == "" {
		*dst = nil
		return nil
	}
	if box == nil {
		return fmt.Errorf("%w: this velod has no secret key to store credentials with", store.ErrInvalidArgument)
	}
	v, err := box.Seal([]byte(plain), secretContext(g.ID, field))
	*dst = v
	return err
}

// OpenCredentials returns g's credentials in the clear, for the data plane to configure.
func OpenCredentials(box *secrets.Box, g *store.InitiatorGroup) (chap.Credentials, error) {
	c := chap.Credentials{User: g.CHAPUser, MutualUser: g.MutualCHAPUser}
	if !g.HasCredentials() {
		return c, nil
	}
	if g.MissingSecrets() {
		return c, fmt.Errorf("initiator group %s (%s) names credentials whose secrets aren't stored (restored from a pool's metadata copy?); set them again", g.Name, g.ID)
	}
	if box == nil {
		return c, fmt.Errorf("initiator group %s (%s) has credentials, but this velod has no secret key", g.Name, g.ID)
	}
	for _, f := range []struct {
		dst    *string
		field  string
		sealed []byte
	}{
		{&c.Secret, "chap_secret", g.CHAPSecretEncrypted},
		{&c.MutualSecret, "mutual_chap_secret", g.MutualCHAPSecretEncrypted},
		{&c.NVMeKey, "nvme_dhchap_key", g.NVMeKeyEncrypted},
		{&c.NVMeCtrlKey, "nvme_dhchap_ctrl_key", g.NVMeCtrlKeyEncrypted},
	} {
		if f.sealed == nil {
			continue
		}
		plain, err := box.Open(f.sealed, secretContext(g.ID, f.field))
		if err != nil {
			return c, fmt.Errorf("initiator group %s (%s), %s: %w", g.Name, g.ID, f.field, err)
		}
		*f.dst = string(plain)
	}
	return c, nil
}
