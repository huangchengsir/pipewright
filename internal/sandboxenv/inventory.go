package sandboxenv

import (
	"context"
	"encoding/json"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

// Paths are constructed solely from validated API identifiers. Discover all
// served versions, because one group's preferred version can omit resources.
var apiName = regexp.MustCompile("^[a-z0-9][a-z0-9-]*(\\.[a-z0-9][a-z0-9-]*)*$")

type apiCollection struct{ group, base, name string }
type discoveredResource struct {
	Name       string
	Namespaced *bool
	Verbs      []string
}

func (k *kube) discover(ctx context.Context) ([]apiCollection, error) {
	var core struct{ Versions []string }
	var apis struct {
		Groups []struct {
			Name     string
			Versions []struct{ GroupVersion, Version string }
		}
	}
	if _, e := k.call(ctx, "GET", "/api", nil, &core); e != nil || !slices.Contains(core.Versions, "v1") {
		return nil, errShared
	}
	if _, e := k.call(ctx, "GET", "/apis", nil, &apis); e != nil || len(apis.Groups) == 0 {
		return nil, errShared
	}
	type served struct{ group, version, path string }
	var versions []served
	for _, v := range core.Versions {
		if !apiName.MatchString(v) {
			return nil, errShared
		}
		versions = append(versions, served{"", v, "/api/" + v})
	}
	for _, g := range apis.Groups {
		if !apiName.MatchString(g.Name) || len(g.Versions) == 0 {
			return nil, errShared
		}
		for _, v := range g.Versions {
			if !apiName.MatchString(v.Version) || v.GroupVersion != g.Name+"/"+v.Version {
				return nil, errShared
			}
			versions = append(versions, served{g.Name, v.GroupVersion, "/apis/" + v.GroupVersion})
		}
	}
	var all []apiCollection
	seen := map[string]bool{}
	for _, v := range versions {
		var discovery struct {
			GroupVersion string
			Resources    []discoveredResource
		}
		if _, e := k.call(ctx, "GET", v.path, nil, &discovery); e != nil || discovery.GroupVersion != v.version || len(discovery.Resources) == 0 {
			return nil, errShared
		}
		for _, r := range discovery.Resources {
			if r.Namespaced == nil || r.Name == "" {
				return nil, errShared
			}
			if !*r.Namespaced || strings.Contains(r.Name, "/") {
				continue
			}
			if !apiName.MatchString(r.Name) {
				return nil, errShared
			}
			if !slices.Contains(r.Verbs, "list") {
				// These are non-persistent request endpoints, not stored objects.
				if len(r.Verbs) == 1 && r.Verbs[0] == "create" && ((v.group == "" && r.Name == "bindings") || (v.group == "authorization.k8s.io" && r.Name == "localsubjectaccessreviews")) {
					continue
				}
				return nil, errShared
			}
			all = append(all, apiCollection{v.group, v.path, r.Name})
			seen[v.group+"/"+r.Name] = true
		}
	}
	// A partial discovery response must not silently omit known collections.
	for _, key := range []string{"/pods", "/services", "/persistentvolumeclaims", "/secrets", "/configmaps", "/serviceaccounts", "/resourcequotas", "networking.k8s.io/networkpolicies", "networking.k8s.io/ingresses", "apps/deployments", "batch/jobs", "rbac.authorization.k8s.io/rolebindings"} {
		if !seen[key] {
			return nil, errShared
		}
	}
	return all, nil
}

type inventoryObject struct {
	Metadata struct {
		Name, Namespace, UID string
		Labels               map[string]string
		OwnerReferences      []struct{ APIVersion, Kind, Name, UID string }
	}
	InvolvedObject, Regarding struct{ UID string }
}
type inventoryList struct {
	events           bool
	Kind, APIVersion string
	Metadata         struct {
		ResourceVersion    string
		Continue           string
		RemainingItemCount *int64
	}
	Items json.RawMessage
}

func (l inventoryList) objects() ([]inventoryObject, error) {
	// Kubernetes can encode an empty PartialObjectMetadataList as items:null.
	// Never infer an empty collection from an omitted field or an event list.
	if string(l.Items) == "null" && !l.events && l.Kind == "PartialObjectMetadataList" &&
		l.APIVersion == "meta.k8s.io/v1" && strings.TrimSpace(l.Metadata.ResourceVersion) != "" &&
		l.Metadata.Continue == "" {
		return []inventoryObject{}, nil
	}
	var items []inventoryObject
	if err := json.Unmarshal(l.Items, &items); err != nil || items == nil {
		return nil, errShared
	}
	return items, nil
}

func (a apiCollection) expected(owner string, obj inventoryObject, records []Resource) bool {
	meta := obj.Metadata
	if meta.Namespace != owner || meta.Name == "" || meta.UID == "" {
		return false
	}
	if a.group == "" && ((a.name == "serviceaccounts" && meta.Name == "default") || (a.name == "configmaps" && meta.Name == "kube-root-ca.crt")) {
		return true
	}
	for _, r := range records {
		if r.ID == "" {
			continue
		}
		// Lifecycle events can outlive the object. Only accept events referring
		// to an immutable UID recorded by this instance.
		if a.name == "events" && ((a.group == "" && obj.InvolvedObject.UID == r.ID) || (a.group == "events.k8s.io" && obj.Regarding.UID == r.ID)) {
			return true
		}
		if r.Status == "removed" {
			continue
		}
		group := ""
		if r.Kind == "networkpolicies" {
			group = "networking.k8s.io"
		}
		if group == a.group && r.Kind == a.name && r.Name == meta.Name && r.ID == meta.UID && meta.Labels[ownerLabel] == owner {
			return true
		}
		if r.Kind != "services" {
			continue
		}
		// Endpoints are generated by the controller for a Service. They must
		// disappear with it before the final inventory.
		if a.group == "" && a.name == "endpoints" && meta.Name == r.Name && meta.Labels["endpoints.kubernetes.io/managed-by"] == "endpoint-controller" {
			return true
		}
		if a.group == "discovery.k8s.io" && a.name == "endpointslices" && len(meta.OwnerReferences) == 1 {
			ref := meta.OwnerReferences[0]
			if ref.APIVersion == "v1" && ref.Kind == "Service" && ref.Name == r.Name && ref.UID == r.ID {
				return true
			}
		}
	}
	return false
}

func (k *kube) inventory(ctx context.Context, owner string, records []Resource) error {
	all, e := k.discover(ctx)
	if e != nil {
		return e
	}
	for _, api := range all {
		path := api.base + "/namespaces/" + owner + "/" + api.name + "?limit=100"
		next := path
		for i := 0; ; i++ {
			if i >= 100 {
				return errShared
			}
			list := inventoryList{events: api.name == "events" && (api.group == "" || api.group == "events.k8s.io")}
			if _, e := k.call(ctx, "GET", next, nil, &list); e != nil {
				return errShared
			}
			items, err := list.objects()
			if err != nil {
				return err
			}
			for _, obj := range items {
				if !api.expected(owner, obj, records) {
					return errShared
				}
			}
			if list.Metadata.Continue == "" {
				if n := list.Metadata.RemainingItemCount; n != nil && *n != 0 {
					return errShared
				}
				break
			}
			next = path + "&continue=" + url.QueryEscape(list.Metadata.Continue)
		}
	}
	return nil
}
