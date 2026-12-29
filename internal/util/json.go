package util

import (
	"encoding/json"
	"reflect"
	"sort"

	jsonpatchv5 "github.com/evanphx/json-patch/v5"
	jd "github.com/josephburnett/jd/lib"
)

func JsonEqual(obj1, obj2 interface{}) (bool, string, error) {
	json1, err := json.Marshal(obj1)
	if err != nil {
		return false, "", err
	}

	json2, err := json.Marshal(obj2)
	if err != nil {
		return false, "", err
	}

	if string(json1) == string(json2) {
		return true, "", nil
	}

	var diff string

	j1, err1 := jd.ReadJsonString(string(json1))
	j2, err2 := jd.ReadJsonString(string(json2))

	if err1 == nil && err2 == nil {
		diff = j1.Diff(j2).Render()
	}

	return false, diff, nil
}

// ChangedJSONPaths returns the sorted paths at which two objects differ, without
// the values, so the result can be logged when the objects hold secrets.
func ChangedJSONPaths(obj1, obj2 interface{}) []string {
	var values [2]interface{}

	for i, obj := range []interface{}{obj1, obj2} {
		data, err := json.Marshal(obj)
		if err != nil {
			return nil
		}

		if err := json.Unmarshal(data, &values[i]); err != nil {
			return nil
		}
	}

	paths := appendChangedPaths(nil, "", values[0], values[1])
	sort.Strings(paths)

	return paths
}

func appendChangedPaths(paths []string, path string, a, b interface{}) []string {
	mapA, okA := a.(map[string]interface{})
	mapB, okB := b.(map[string]interface{})

	if !okA || !okB {
		if reflect.DeepEqual(a, b) {
			return paths
		}

		return append(paths, path)
	}

	for key, valueA := range mapA {
		valueB, ok := mapB[key]
		if !ok {
			paths = append(paths, path+"/"+key)
			continue
		}

		paths = appendChangedPaths(paths, path+"/"+key, valueA, valueB)
	}

	for key := range mapB {
		if _, ok := mapA[key]; !ok {
			paths = append(paths, path+"/"+key)
		}
	}

	return paths
}

// NormalizeJSON normalizes a value for stable comparison by JSON round-tripping
// (to unify Go types like int→float64, map[string]string→map[string]interface{})
// and stripping null values and empty maps. This handles Kong's config normalization
// where null fields are stored explicitly and nil maps become empty objects {}.
func NormalizeJSON(obj interface{}) (interface{}, error) {
	data, err := json.Marshal(obj)
	if err != nil {
		return nil, err
	}

	var normalized interface{}
	if err := json.Unmarshal(data, &normalized); err != nil {
		return nil, err
	}

	return stripEmpty(normalized), nil
}

func stripEmpty(v interface{}) interface{} {
	switch t := v.(type) {
	case map[string]interface{}:
		m := make(map[string]interface{})

		for k, val := range t {
			if val == nil {
				continue
			}

			cleaned := stripEmpty(val)
			if cm, ok := cleaned.(map[string]interface{}); ok && len(cm) == 0 {
				continue
			}

			m[k] = cleaned
		}

		return m
	case []interface{}:
		a := make([]interface{}, len(t))
		for i, val := range t {
			a[i] = stripEmpty(val)
		}

		return a
	default:
		return v
	}
}

func JsonMerge(obj1, obj2, result interface{}) error {
	json1, err := json.Marshal(obj1)
	if err != nil {
		return err
	}

	json2, err := json.Marshal(obj2)
	if err != nil {
		return err
	}

	merge, err := jsonpatchv5.MergePatch(json1, json2)
	if err != nil {
		return err
	}

	err = json.Unmarshal(merge, result)
	if err != nil {
		return err
	}

	return nil
}
