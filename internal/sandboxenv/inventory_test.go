package sandboxenv

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNamespaceRemovalRequiresFullDiscovery(t *testing.T) {
	const owner = "pw-inventory"
	token := filepath.Join(t.TempDir(), "token")
	if e := os.WriteFile(token, []byte("fixture"), 0600); e != nil {
		t.Fatal(e)
	}
	endpoints := map[string][]string{
		"v1":      {"pods", "services", "secrets", "configmaps", "persistentvolumeclaims", "serviceaccounts", "resourcequotas", "events"},
		"apps/v1": {"deployments"}, "batch/v1": {"jobs"}, "networking.k8s.io/v1": {"ingresses", "networkpolicies"}, "rbac.authorization.k8s.io/v1": {"rolebindings"},
		"example.test/v1": {"foos"}, "example.test/v2": {"bars"},
	}
	groupList := []object{}
	for _, group := range []string{"apps", "batch", "networking.k8s.io", "rbac.authorization.k8s.io", "example.test"} {
		versions := []object{{"groupVersion": group + "/v1", "version": "v1"}}
		if group == "example.test" {
			versions = append(versions, object{"groupVersion": group + "/v2", "version": "v2"})
		}
		groupList = append(groupList, object{"name": group, "versions": versions, "preferredVersion": versions[0]})
	}
	for _, mode := range []string{
		"deployments", "jobs", "ingresses", "rolebindings", "foos", "bars", "discovery denied", "invalid response", "cannot list", "missing verbs", "incomplete", "pagination", "clear",
		"empty metadata", "missing items", "null untyped", "null wrong version", "null unversioned", "null incomplete", "null continuation", "null events",
	} {
		t.Run(mode, func(t *testing.T) {
			deleted := false
			ns := "/api/v1/namespaces/" + owner
			k := &kube{target: Target{Provider: "kubernetes", Cluster: &Cluster{URL: "https://example.invalid", Token: token}}}
			k.client = &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
				path := req.URL.Path
				status := 200
				var result object
				switch path {
				case ns:
					if req.Method == "DELETE" {
						deleted = true
					} else if deleted {
						status = 404
					}
					result = object{"metadata": object{"uid": "original", "resourceVersion": "4", "labels": object{ownerLabel: owner}}}
				case "/api":
					result = object{"versions": []string{"v1"}}
				case "/apis":
					result = object{"groups": groupList}
				default:
					root, kind, isList := strings.Cut(path, "/namespaces/"+owner+"/")
					v := strings.TrimPrefix(strings.TrimPrefix(root, "/apis/"), "/api/")
					if !isList {
						descriptors := []object{}
						for _, name := range endpoints[v] {
							if name == "deployments" && mode == "incomplete" {
								continue
							}
							verbs := []string{"list", "get"}
							if name == "bars" && mode == "missing verbs" {
								verbs = []string{"get"}
							}
							descriptors = append(descriptors, object{"name": name, "namespaced": true, "verbs": verbs})
						}
						result = object{"groupVersion": v, "resources": descriptors}
						if v == "example.test/v2" && mode == "discovery denied" {
							status = 403
						}
						break
					}
					if kind == "secrets" && !strings.Contains(req.Header.Get("Accept"), "PartialObjectMetadataList") {
						t.Fatal("requested full secret bodies")
					}
					result = object{"items": []object{}}
					if mode == kind || kind == "foos" && mode == "pagination" && req.URL.Query().Get("continue") == "more/+" {
						result["items"] = []object{{"metadata": object{"name": "other", "uid": "other", "namespace": owner, "labels": object{ownerLabel: owner}}}}
					} else if kind == "events" && mode == "null events" {
						result = object{"kind": "PartialObjectMetadataList", "apiVersion": "meta.k8s.io/v1", "metadata": object{"resourceVersion": "651"}, "items": nil}
					} else if kind == "foos" {
						meta := object{"resourceVersion": "651"}
						result = object{"kind": "PartialObjectMetadataList", "apiVersion": "meta.k8s.io/v1", "metadata": meta, "items": []object{}}
						switch mode {
						case "empty metadata", "null untyped", "null wrong version", "null unversioned", "null incomplete", "null continuation":
							result["items"] = nil
							switch mode {
							case "null untyped":
								delete(result, "kind")
							case "null wrong version":
								result["apiVersion"] = "example.test/v1"
							case "null unversioned":
								delete(meta, "resourceVersion")
							case "null incomplete":
								meta["remainingItemCount"] = 1
							case "null continuation":
								meta["continue"] = "token"
							}
						case "missing items":
							delete(result, "items")
						case "pagination":
							result["metadata"] = object{"continue": "more/+"}
						case "cannot list":
							status = 403
						case "invalid response":
							result = object{}
						}
					}
				}
				b, _ := json.Marshal(result)
				return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(string(b)))}, nil
			})}
			nsRecord := resource("namespaces", owner, "")
			nsRecord.ID = "original"
			err := k.remove(context.Background(), owner, nsRecord)
			if mode == "clear" || mode == "empty metadata" {
				if !deleted || err != nil {
					t.Fatal(deleted, err)
				}
				return
			}
			if deleted || !errors.Is(err, errShared) {
				t.Fatal("unsafe namespace delete", deleted, err)
			}
		})
	}
}

func TestInventoryDoesNotTrustLabelOrNameAlone(t *testing.T) {
	records := []Resource{{Kind: "services", Name: "web", ID: "svc-id", Status: "created"}}
	var obj inventoryObject
	obj.Metadata.Name = "web"
	obj.Metadata.Namespace = "pw-1"
	obj.Metadata.UID = "svc-id"
	obj.Metadata.Labels = map[string]string{ownerLabel: "pw-1"}
	api := apiCollection{name: "services"}
	if !api.expected("pw-1", obj, records) {
		t.Fatal("missing approved resource")
	}
	api.group = "example.test"
	if api.expected("pw-1", obj, records) {
		t.Fatal("custom resource name collision")
	}
	api.group = ""
	obj.Metadata.UID = "spoof"
	if api.expected("pw-1", obj, records) {
		t.Fatal("replacement")
	}
}
