package cloud

import (
	"bytes"
	"encoding/json"
	"reflect"
	"sort"
	"strings"

	"vetrolog/internal/localstore"
)

// Fields that are about this computer, not the account: file paths. Once a
// device has its own value, other devices' values never replace it.
var deviceLocalFields = map[string][][]string{
	localstore.KindConnection: {{"filePath"}, {"sslCert"}, {"sslKey"}, {"sslRootCert"}, {"ssh", "privateKey"}},
}

// Fields ignored when comparing (each device stamps its own).
var volatileFields = []string{"updatedAt"}

func decodeObject(raw json.RawMessage) map[string]any {
	if len(raw) == 0 {
		return map[string]any{}
	}
	var m map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if dec.Decode(&m) != nil || m == nil {
		return map[string]any{}
	}
	for _, f := range volatileFields {
		delete(m, f)
	}
	return m
}

// sameContent reports whether two records are equal, ignoring timestamps.
func sameContent(a, b json.RawMessage) bool {
	return reflect.DeepEqual(decodeObject(a), decodeObject(b))
}

// mergeObjects is a field-level three-way merge. A field changed on one
// side only takes that change; changed on both sides to different values,
// the newer side wins and the field is reported as a conflict.
func mergeObjects(base, local, remote map[string]any, localNewer bool, prefix string, conflicts *[]string) map[string]any {
	out := map[string]any{}
	keys := map[string]bool{}
	for _, m := range []map[string]any{local, remote} {
		for k := range m {
			keys[k] = true
		}
	}
	for k := range keys {
		b, bOK := base[k]
		l, lOK := local[k]
		r, rOK := remote[k]
		pick := func(v any, ok bool) {
			if ok {
				out[k] = v
			}
		}
		switch {
		case lOK == rOK && reflect.DeepEqual(l, r):
			pick(l, lOK)
		case bOK == lOK && reflect.DeepEqual(b, l): // only remote changed
			pick(r, rOK)
		case bOK == rOK && reflect.DeepEqual(b, r): // only local changed
			pick(l, lOK)
		default:
			lm, lIsMap := l.(map[string]any)
			rm, rIsMap := r.(map[string]any)
			if lIsMap && rIsMap {
				bm, _ := b.(map[string]any)
				if bm == nil {
					bm = map[string]any{}
				}
				out[k] = mergeObjects(bm, lm, rm, localNewer, prefix+k+".", conflicts)
				continue
			}
			*conflicts = append(*conflicts, prefix+k)
			if localNewer {
				pick(l, lOK)
			} else {
				pick(r, rOK)
			}
		}
	}
	return out
}

func getPath(m map[string]any, path []string) (any, bool) {
	var cur any = m
	for _, p := range path {
		obj, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		if cur, ok = obj[p]; !ok {
			return nil, false
		}
	}
	return cur, true
}

func setPath(m map[string]any, path []string, v any) {
	for _, p := range path[:len(path)-1] {
		next, ok := m[p].(map[string]any)
		if !ok {
			return // the parent (e.g. ssh) is gone in the result: nothing to keep
		}
		m = next
	}
	m[path[len(path)-1]] = v
}

// isLocalPath reports a device-specific value worth keeping: a non-empty
// file path (not pasted key material, which syncs).
func isLocalPath(v any) bool {
	s, ok := v.(string)
	return ok && s != "" && !strings.Contains(s, "-----BEGIN")
}

// keepDeviceLocal copies this device's file paths into an incoming record.
func keepDeviceLocal(kind string, local, incoming map[string]any) {
	for _, path := range deviceLocalFields[kind] {
		if v, ok := getPath(local, path); ok && isLocalPath(v) {
			setPath(incoming, path, v)
		}
	}
}

// mergeRecords merges a local edit with a remote one, given the last
// version both started from (base, may be nil). It returns the merged
// record and the fields both sides changed differently.
func mergeRecords(kind string, base, local, remote json.RawMessage, localNewer bool) (json.RawMessage, []string, error) {
	if kind == localstore.KindPref {
		// Settings are one value: the newer one wins.
		if localNewer {
			return local, nil, nil
		}
		return remote, nil, nil
	}
	l := decodeObject(local)
	var conflicts []string
	merged := mergeObjects(decodeObject(base), l, decodeObject(remote), localNewer, "", &conflicts)
	keepDeviceLocal(kind, l, merged)
	sort.Strings(conflicts)
	out, err := json.Marshal(merged)
	return out, conflicts, err
}

// withDeviceLocal returns remote with this device's file paths kept.
func withDeviceLocal(kind string, local, remote json.RawMessage) (json.RawMessage, error) {
	if len(deviceLocalFields[kind]) == 0 || len(local) == 0 {
		return remote, nil
	}
	r := decodeObject(remote)
	keepDeviceLocal(kind, decodeObject(local), r)
	return json.Marshal(r)
}
