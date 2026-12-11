package csi

// Real host identities (docs/design/p2-1-host-identities.md). A node connects under the host's
// own NVMe host NQN and host ID (/etc/nvme/hostnqn, /etc/nvme/hostid) and iSCSI initiator name
// (/etc/iscsi/initiatorname.iscsi), not names made up from the node name. The node plugin reports
// them in a ConfigMap (velocor-node-<node>, labelled csi.velocor.io/node-identity, owned by the
// Node); the controller registers them on the appliance, moving a node from the names it has
// only while the node has no exports, and tells the node which names to use in the publish
// context. Chart value node.identity: host (default) or derived (the made-up names, as before).

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/velocor/velocor/internal/dataplane"
)

// IdentityMode says which names nodes connect under.
type IdentityMode string

const (
	IdentityHost    IdentityMode = "host"    // the host's own, where it has them
	IdentityDerived IdentityMode = "derived" // made up from the node name
)

const (
	identityLabel     = "csi.velocor.io/node-identity"
	identityPrefix    = "velocor-node-"
	pcHostNQN         = "host_nqn"      // publish context: the NVMe host NQN to connect with
	pcInitiatorIQN    = "initiator_iqn" // publish context: the iSCSI initiator name
	identityRetryTime = 2 * time.Minute
)

// HostIdentity is what a node connects under. Empty fields: none (the derived names apply).
type HostIdentity struct {
	HostNQN      string `json:"host_nqn,omitempty"`
	HostID       string `json:"host_id,omitempty"` // goes with HostNQN: Linux refuses a known NQN with another ID
	InitiatorIQN string `json:"initiator_iqn,omitempty"`
}

// derivedIdentity is the made-up identity of a node, as before real identities.
func derivedIdentity(nodeID string) HostIdentity {
	nqn := nodeHostNQN(nodeID)
	return HostIdentity{HostNQN: nqn, HostID: deterministicHostID(nqn), InitiatorIQN: nodeInitiatorIQN(nodeID)}
}

var uuidRE = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// The appliance's own checks, so a node never reports a name the appliance would refuse.
func validHostNQN(s string) bool { return s != "" && dataplane.ValidateNQN(s) == nil }
func validIQN(s string) bool     { return s != "" && dataplane.ValidateIQN(s) == nil }

// valid drops what isn't usable: an NQN without its host ID, malformed names.
func (h HostIdentity) valid() HostIdentity {
	h.HostID = strings.ToLower(h.HostID)
	if !validHostNQN(h.HostNQN) || !uuidRE.MatchString(h.HostID) {
		h.HostNQN, h.HostID = "", ""
	}
	if !validIQN(h.InitiatorIQN) {
		h.InitiatorIQN = ""
	}
	return h
}

// ReadHostIdentity reads the host's identity files under root ("/" in the node plugin, which
// mounts /etc/nvme and /etc/iscsi from the host). notes says what's missing or unusable.
func ReadHostIdentity(root string) (id HostIdentity, notes []string) {
	read := func(rel string) string {
		b, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			notes = append(notes, fmt.Sprintf("%s: %v", rel, err))
			return ""
		}
		return string(b)
	}
	firstLine := func(s string) string {
		for _, l := range strings.Split(s, "\n") {
			if l = strings.TrimSpace(l); l != "" && !strings.HasPrefix(l, "#") {
				return l
			}
		}
		return ""
	}
	id.HostNQN = firstLine(read("etc/nvme/hostnqn"))
	id.HostID = firstLine(read("etc/nvme/hostid"))
	for _, l := range strings.Split(read("etc/iscsi/initiatorname.iscsi"), "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(l), "="); ok && strings.TrimSpace(k) == "InitiatorName" {
			id.InitiatorIQN = strings.TrimSpace(v)
		}
	}
	got := id.valid()
	if got.HostNQN == "" && id.HostNQN != "" {
		notes = append(notes, fmt.Sprintf("NVMe host NQN %q / host ID %q unusable", id.HostNQN, id.HostID))
	}
	if got.InitiatorIQN == "" && id.InitiatorIQN != "" {
		notes = append(notes, fmt.Sprintf("iSCSI initiator name %q unusable", id.InitiatorIQN))
	}
	return got, notes
}

// NodeIdentities is where the controller finds the identities nodes reported, and says what's
// wrong with one.
type NodeIdentities interface {
	// Reported returns every node's reported identity, by node ID.
	Reported(ctx context.Context) (map[string]HostIdentity, error)
	// Warn records a warning event on a node.
	Warn(ctx context.Context, nodeID, reason, message string)
}

// KubeNodeIdentities reads the identity ConfigMaps in the driver's namespace.
type KubeNodeIdentities struct {
	k         *kubeClient
	namespace string
	// Logger: the driver's (nil: slog's default).
	Logger *slog.Logger
}

func (n *KubeNodeIdentities) log() *slog.Logger {
	if n.Logger != nil {
		return n.Logger
	}
	return slog.Default()
}

// NewKubeNodeIdentities uses the pod's service account; namespace is the driver's.
func NewKubeNodeIdentities(namespace string) (*KubeNodeIdentities, error) {
	if namespace == "" {
		return nil, fmt.Errorf("the driver's namespace is unknown (POD_NAMESPACE unset)")
	}
	k, err := inClusterClient()
	if err != nil {
		return nil, err
	}
	return &KubeNodeIdentities{k: k, namespace: namespace}, nil
}

func (n *KubeNodeIdentities) Reported(ctx context.Context) (map[string]HostIdentity, error) {
	var list struct {
		Items []configMap `json:"items"`
	}
	path := "/api/v1/namespaces/" + url.PathEscape(n.namespace) + "/configmaps?labelSelector=" + url.QueryEscape(identityLabel)
	if code, err := n.k.doJSON(ctx, http.MethodGet, path, "", nil, &list); err != nil || code != http.StatusOK {
		return nil, fmt.Errorf("list node identities: HTTP %d %v", code, err)
	}
	out := make(map[string]HostIdentity, len(list.Items))
	for _, cm := range list.Items {
		node := cm.Data["node"]
		if node == "" || cm.Metadata.Name != kubeName(identityPrefix, node) {
			continue // not one we wrote
		}
		out[node] = HostIdentity{HostNQN: cm.Data["host_nqn"], HostID: cm.Data["host_id"], InitiatorIQN: cm.Data["initiator_iqn"]}.valid()
	}
	return out, nil
}

// Warn records a warning event on the node's identity ConfigMap, in the driver's namespace. An
// event on the Node itself would have to go in "default" (the API server puts a cluster-scoped
// object's events there), and the driver needs no access outside its namespace. `kubectl get
// events -n <driver namespace>` and `kubectl describe configmap velocor-node-<node>` show it.
func (n *KubeNodeIdentities) Warn(ctx context.Context, nodeID, reason, message string) {
	now := time.Now().UTC().Format(time.RFC3339)
	name := kubeName(identityPrefix, nodeID)
	ev := map[string]any{
		"apiVersion": "v1",
		"kind":       "Event",
		"metadata":   map[string]any{"generateName": name + ".", "namespace": n.namespace},
		"involvedObject": map[string]any{"apiVersion": "v1", "kind": "ConfigMap", "name": name,
			"namespace": n.namespace},
		"reason":         reason,
		"message":        "node " + nodeID + ": " + message,
		"type":           "Warning",
		"source":         map[string]any{"component": "velocor-csi-controller"},
		"firstTimestamp": now,
		"lastTimestamp":  now,
		"count":          1,
	}
	body, _ := json.Marshal(ev)
	if code, err := n.k.do(ctx, http.MethodPost, "/api/v1/namespaces/"+url.PathEscape(n.namespace)+"/events", "application/json", body); err != nil || code >= 300 {
		n.log().Warn("can't record an event on the node", "node", nodeID, "reason", reason, "http_status", code, "err", err, "message", message)
	}
}

// PublishNodeIdentity writes the node's identity ConfigMap, owned by its Node so that it goes
// with it.
func PublishNodeIdentity(ctx context.Context, namespace, nodeID string, id HostIdentity) error {
	if namespace == "" {
		return fmt.Errorf("the driver's namespace is unknown (POD_NAMESPACE unset)")
	}
	k, err := inClusterClient()
	if err != nil {
		return err
	}
	return publishNodeIdentity(ctx, k, namespace, nodeID, id)
}

func publishNodeIdentity(ctx context.Context, k *kubeClient, namespace, nodeID string, id HostIdentity) error {
	var node struct {
		Metadata objectMeta `json:"metadata"`
	}
	if code, err := k.doJSON(ctx, http.MethodGet, "/api/v1/nodes/"+url.PathEscape(nodeID), "", nil, &node); err != nil || code != http.StatusOK {
		return fmt.Errorf("get node %s: HTTP %d %v", nodeID, code, err)
	}
	name := kubeName(identityPrefix, nodeID)
	base := "/api/v1/namespaces/" + url.PathEscape(namespace) + "/configmaps"
	cm := configMap{
		APIVersion: "v1",
		Kind:       "ConfigMap",
		Metadata: objectMeta{
			Name:            name,
			Namespace:       namespace,
			Labels:          map[string]string{identityLabel: "true"},
			OwnerReferences: []ownerReference{{APIVersion: "v1", Kind: "Node", Name: nodeID, UID: node.Metadata.UID}},
		},
		Data: map[string]string{"node": nodeID, "host_nqn": id.HostNQN, "host_id": id.HostID, "initiator_iqn": id.InitiatorIQN},
	}
	var cur configMap
	code, err := k.doJSON(ctx, http.MethodGet, base+"/"+url.PathEscape(name), "", nil, &cur)
	if err != nil {
		return fmt.Errorf("get ConfigMap %s: HTTP %d %v", name, code, err)
	}
	if code == http.StatusNotFound {
		body, _ := json.Marshal(cm)
		if code, err := k.do(ctx, http.MethodPost, base, "application/json", body); err != nil || code != http.StatusCreated {
			return fmt.Errorf("create ConfigMap %s: HTTP %d %v", name, code, err)
		}
		return nil
	}
	cm.Metadata.ResourceVersion = cur.Metadata.ResourceVersion
	body, _ := json.Marshal(cm)
	if code, err := k.do(ctx, http.MethodPut, base+"/"+url.PathEscape(name), "application/json", body); err != nil || code != http.StatusOK {
		return fmt.Errorf("update ConfigMap %s: HTTP %d %v", name, code, err)
	}
	return nil
}

// PublishNodeIdentityRetrying publishes the node's identity before the node registers with the
// kubelet, retrying for up to two minutes; after that it keeps trying in the background, and
// until it succeeds the controller uses the derived names (which are always safe).
func PublishNodeIdentityRetrying(ctx context.Context, logger *slog.Logger, namespace, nodeID string, id HostIdentity) {
	try := func() bool {
		c, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		err := PublishNodeIdentity(c, namespace, nodeID, id)
		if err != nil {
			logger.Warn("node identity not reported", "err", err)
		}
		return err == nil
	}
	deadline := time.Now().Add(identityRetryTime)
	for delay := time.Second; ; delay = min(delay*2, 30*time.Second) {
		if try() {
			logger.Info("node identity reported", "host_nqn", id.HostNQN, "initiator_iqn", id.InitiatorIQN)
			return
		}
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(delay)
	}
	logger.Warn("node identity not reported yet; registering anyway (the derived names apply until it is), still trying")
	go func() {
		for !try() {
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Minute):
			}
		}
		logger.Info("node identity reported", "host_nqn", id.HostNQN, "initiator_iqn", id.InitiatorIQN)
	}()
}

// warnOnce records a warning on a node at most once an hour per reason (publishes repeat).
type warnOnce struct {
	mu   sync.Mutex
	last map[string]time.Time
}

func (w *warnOnce) should(key string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.last == nil {
		w.last = map[string]time.Time{}
	}
	if t, ok := w.last[key]; ok && time.Since(t) < time.Hour {
		return false
	}
	w.last[key] = time.Now()
	return true
}
