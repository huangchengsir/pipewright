package sandboxenv

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Cluster is host configuration, never a request DTO. A dedicated projected
// service-account token is read locally for each API call to permit rotation.
type Cluster struct {
	URL     string `json:"url"`
	CA      string `json:"caFile"`
	Token   string `json:"tokenFile"`
	Ingress string `json:"ingressNamespace"`
}

func (c Cluster) valid() bool {
	u, e := url.Parse(c.URL)
	return e == nil && u.Scheme == "https" && u.Host != "" && u.User == nil && u.Path == "" && u.RawQuery == "" && u.Fragment == "" && filepath.IsAbs(c.CA) && filepath.IsAbs(c.Token) && nameRE.MatchString(c.Ingress)
}

type kube struct {
	target Target
	key    string
	client *http.Client
}

func kubernetesProvider(t Target) (provider, error) {
	ca, e := os.ReadFile(t.Cluster.CA)
	roots := x509.NewCertPool()
	if e != nil || !roots.AppendCertsFromPEM(ca) {
		return nil, errUnavailable
	}
	client := &http.Client{Timeout: 12 * time.Second, Transport: &http.Transport{DisableKeepAlives: true, TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots}},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return &kube{target: t, key: digest([]any{t, digest(ca)}), client: client}, nil
}
func (k *kube) binding() string { return k.key }

type object = map[string]any
type metadata struct {
	Name, UID, ResourceVersion string
	Labels                     map[string]string
}
type kubeResult struct {
	Metadata metadata
	Items    []struct{ Metadata metadata }
	Status   struct {
		Phase      string
		Conditions []struct{ Type, Status string }
	}
}

func (k *kube) call(ctx context.Context, method, path string, payload any, result any) (int, error) {
	if method != http.MethodGet {
		if e := guard(ctx); e != nil {
			return 0, e
		}
	}
	cluster := k.target.Cluster
	token, e := os.ReadFile(cluster.Token)
	if e != nil || len(token) > 16384 || len(token) == 0 {
		return 0, errUnavailable
	}
	defer clear(token)
	var data []byte
	if payload != nil {
		data, e = json.Marshal(payload)
		if e != nil {
			return 0, errInvalid
		}
	}
	req, e := http.NewRequestWithContext(ctx, method, cluster.URL+path, bytes.NewReader(data))
	if e != nil {
		return 0, errInvalid
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	req.Header.Set("Content-Type", "application/json")
	if page, ok := result.(*inventoryList); ok && !page.events {
		req.Header.Set("Accept", "application/json;as=PartialObjectMetadataList;g=meta.k8s.io;v=v1")
	}
	res, e := k.client.Do(req)
	if e != nil {
		return 0, errUnavailable
	}
	defer res.Body.Close()
	code := res.StatusCode
	if code < 200 || code >= 300 {
		return code, errUnavailable
	}
	if result != nil {
		body, e := io.ReadAll(io.LimitReader(res.Body, 1<<20+1))
		if e != nil || len(body) > 1<<20 || json.Unmarshal(body, result) != nil {
			return code, errUnavailable
		}
	}
	return code, nil
}
func (k *kube) check(ctx context.Context, nodes []Node) error {
	var ns kubeResult
	_, e := k.call(ctx, "GET", "/api/v1/namespaces/kube-system", nil, &ns)
	if e != nil || ns.Metadata.UID != k.target.Identity {
		return errIdentity
	}
	// Operators attest CNI enforcement and exclusive namespace admission. A
	// cluster that merely serves the NetworkPolicy API does not prove isolation.
	if ns.Metadata.Labels["pipewright.io/sandbox-isolation"] != "enforced" {
		return errUnavailable
	}
	return nil
}
func (k *kube) foundation(owner string, nodes []Node, entry string) []Resource {
	out := []Resource{resource("namespaces", owner, ""), resource("resourcequotas", "budget", ""), resource("serviceaccounts", "sandbox", ""), resource("networkpolicies", "isolation", ""), resource("networkpolicies", "entry", entry)}
	for _, n := range nodes {
		out = append(out, resource("services", n.Name, n.Name))
	}
	return out
}
func (k *kube) workload(_ string, n Node) Resource { return resource("pods", n.Name, n.Name) }
func collection(owner, kind string) string {
	if kind == "namespaces" {
		return "/api/v1/namespaces"
	}
	group := "/api/v1"
	if kind == "networkpolicies" {
		group = "/apis/networking.k8s.io/v1"
	}
	return group + "/namespaces/" + owner + "/" + kind
}
func resources(b Limits) object {
	return object{"cpu": strconv.Itoa(b.CPU) + "m", "memory": strconv.Itoa(b.Memory) + "Mi", "ephemeral-storage": strconv.Itoa(b.Disk) + "Mi"}
}
func (k *kube) manifest(owner string, r Resource, n Node, b Limits) (object, error) {
	labels := object{ownerLabel: owner}
	meta := object{"name": r.Name, "labels": labels}
	manifest := object{"apiVersion": "v1", "metadata": meta}
	if r.Kind != "namespaces" {
		meta["namespace"] = owner
	}
	switch r.Kind {
	case "namespaces":
		manifest["kind"] = "Namespace"
		labels["pod-security.kubernetes.io/enforce"] = "restricted"
	case "serviceaccounts":
		manifest["kind"] = "ServiceAccount"
		manifest["automountServiceAccountToken"] = false
	case "resourcequotas":
		manifest["kind"] = "ResourceQuota"
		hard := object{}
		for key, value := range resources(b) {
			hard["limits."+key] = value
			hard["requests."+key] = value
		}
		manifest["spec"] = object{"hard": hard}
	case "networkpolicies":
		manifest["kind"] = "NetworkPolicy"
		manifest["apiVersion"] = "networking.k8s.io/v1"
		same := object{"podSelector": object{"matchLabels": object{ownerLabel: owner}}}
		ns := func(name string) object {
			return object{"namespaceSelector": object{"matchLabels": object{"kubernetes.io/metadata.name": name}}}
		}
		dns := ns("kube-system")
		dns["podSelector"] = object{"matchLabels": object{"k8s-app": "kube-dns"}}
		manifest["spec"] = object{"podSelector": object{}, "policyTypes": []string{"Ingress", "Egress"},
			"ingress": []object{{"from": []object{same}}},
			"egress":  []object{{"to": []object{same}}, {"to": []object{dns}, "ports": []object{{"port": 53, "protocol": "TCP"}, {"port": 53, "protocol": "UDP"}}}}}
		if r.Name == "entry" {
			manifest["spec"] = object{"podSelector": object{"matchLabels": object{ownerLabel: owner, "app": n.Name}}, "policyTypes": []string{"Ingress"},
				"ingress": []object{{"from": []object{ns(k.target.Cluster.Ingress)}, "ports": []object{{"port": n.Port, "protocol": "TCP"}}}}}
		}
	case "services":
		manifest["kind"] = "Service"
		manifest["spec"] = object{"type": "ClusterIP", "selector": object{ownerLabel: owner, "app": n.Name}, "ports": []object{{"port": n.Port, "targetPort": n.Port}}}
	case "pods":
		manifest["kind"] = "Pod"
		labels["app"] = n.Name
		probe := object{"periodSeconds": 2, "failureThreshold": 3, "successThreshold": 1}
		if n.Health == "tcp" {
			probe["tcpSocket"] = object{"port": n.Port}
		} else {
			probe["httpGet"] = object{"path": n.Health, "port": n.Port}
		}
		sec := object{"runAsNonRoot": true, "runAsUser": n.UID, "runAsGroup": n.UID, "fsGroup": n.UID, "seccompProfile": object{"type": "RuntimeDefault"}}
		data := object{"name": "data", "emptyDir": object{"sizeLimit": strconv.Itoa(n.Disk) + "Mi"}}
		container := object{"name": n.Name, "image": n.Image, "imagePullPolicy": "Never", "readinessProbe": probe,
			"securityContext": object{"readOnlyRootFilesystem": true, "allowPrivilegeEscalation": false, "capabilities": object{"drop": []string{"ALL"}}},
			"resources":       object{"requests": resources(n.Limits), "limits": resources(n.Limits)}, "volumeMounts": []object{{"name": "data", "mountPath": n.Data}}}
		manifest["spec"] = object{"restartPolicy": "Never", "serviceAccountName": "sandbox", "automountServiceAccountToken": false,
			"enableServiceLinks": false, "securityContext": sec, "containers": []object{container}, "volumes": []object{data}}
	default:
		return nil, errInvalid
	}
	return manifest, nil
}
func (k *kube) create(ctx context.Context, owner string, r Resource, n Node, b Limits) (string, error) {
	if r.Kind != "namespaces" {
		ns, e := received(ctx, "namespaces", owner)
		if e != nil {
			return "", e
		}
		if _, e = k.lookup(ctx, owner, ns); e != nil {
			return "", e
		}
	}
	doc, e := k.manifest(owner, r, n, b)
	if e != nil {
		return "", e
	}
	var res kubeResult
	_, e = k.call(ctx, "POST", collection(owner, r.Kind), doc, &res)
	if e != nil || res.Metadata.Name != r.Name || res.Metadata.Labels[ownerLabel] != owner || res.Metadata.UID == "" {
		return "", errUnknown
	}
	return res.Metadata.UID, nil
}
func (k *kube) lookup(ctx context.Context, owner string, r Resource) (kubeResult, error) {
	var obj kubeResult
	_, e := k.call(ctx, "GET", collection(owner, r.Kind)+"/"+r.Name, nil, &obj)
	if e != nil || obj.Metadata.Labels[ownerLabel] != owner || obj.Metadata.UID != r.ID || obj.Metadata.ResourceVersion == "" {
		return obj, errIdentity
	}
	return obj, nil
}
func (k *kube) ready(ctx context.Context, owner string, r Resource, n Node) (string, error) {
	port := strconv.Itoa(n.Port)
	err := poll(ctx, func() (bool, error) {
		pod, e := k.lookup(ctx, owner, r)
		if e != nil {
			return false, e
		}
		if pod.Status.Phase == "Failed" || pod.Status.Phase == "Succeeded" {
			return false, errHealth
		}
		for _, cond := range pod.Status.Conditions {
			if cond.Type == "Ready" && cond.Status == "True" {
				if n.Health == "tcp" {
					return true, nil
				}
				_, e = k.call(ctx, "GET", collection(owner, "services")+"/"+n.Name+":"+port+"/proxy"+n.Health, nil, nil)
				return e == nil, nil
			}
		}
		return false, nil
	})
	return "http://" + n.Name + "." + owner + ".svc:" + port, err
}
func (k *kube) verify(ctx context.Context, owner string, records []Resource) error {
	verified := false
	for _, r := range records {
		if r.Status == "removed" {
			continue
		}
		if r.ID == "" {
			return errUnknown
		}
		if r.Kind == "namespaces" && r.Name == owner {
			if _, e := k.lookup(ctx, owner, r); e != nil {
				return e
			}
			verified = true
		}
	}
	if !verified && len(records) > 0 {
		return errIdentity
	}
	if !verified {
		return nil
	}
	return k.inventory(ctx, owner, records)
}
func (k *kube) remove(ctx context.Context, owner string, r Resource) error {
	obj, e := k.lookup(ctx, owner, r)
	if e != nil {
		return e
	}
	if r.Kind == "namespaces" {
		records, _ := ctx.Value(receiptsKey{}).([]Resource)
		if e = k.inventory(ctx, owner, records); e != nil {
			return e
		}
	}
	del := object{"kind": "DeleteOptions", "apiVersion": "v1", "propagationPolicy": "Foreground",
		"preconditions": object{"uid": r.ID, "resourceVersion": obj.Metadata.ResourceVersion}}
	path := collection(owner, r.Kind) + "/" + r.Name
	if _, e = k.call(ctx, "DELETE", path, del, nil); e != nil {
		return errUnknown
	}
	return poll(ctx, func() (bool, error) {
		var remaining kubeResult
		status, e := k.call(ctx, "GET", path, nil, &remaining)
		if status == http.StatusNotFound {
			return true, nil
		}
		if e != nil || remaining.Metadata.UID != r.ID {
			return false, errIdentity
		}
		return false, nil
	})
}
