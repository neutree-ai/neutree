// Package i18n holds the message catalog for text the server renders for
// people outside the console, such as alert webhooks. Each locale is one JSON
// file named after its BCP 47 tag, in i18next format with {{name}}
// placeholders. en-US is built in and is the fallback.
package i18n

import (
	"embed"
	"encoding/json"
	"io/fs"
	"path"
	"regexp"
	"sort"
	"strings"
	"sync"

	"github.com/pkg/errors"
)

// Fallback is the locale used when a requested one is not registered.
const Fallback = "en-US"

const nativeNameKey = "nativeName"

//go:embed locales/*.json
var builtin embed.FS

// Locale is one registered locale. Messages is its file without nativeName.
type Locale struct {
	Code       string         `json:"code"`
	NativeName string         `json:"nativeName"`
	Messages   map[string]any `json:"messages"`
}

type entry struct {
	locale Locale
	// flat maps dotted keys (alert.stale) to message text.
	flat map[string]string
}

var (
	mu        sync.RWMutex
	locales   = map[string]*entry{}
	seedOnce  sync.Once
	errSeeded error
)

var placeholder = regexp.MustCompile(`{{\s*([A-Za-z0-9_]+)\s*}}`)

func seed() {
	seedOnce.Do(func() {
		sub, err := fs.Sub(builtin, "locales")
		if err == nil {
			err = register(sub)
		}

		errSeeded = err
	})

	if errSeeded != nil {
		panic(errors.Wrap(errSeeded, "built-in locale catalog is invalid"))
	}
}

// Register adds every *.json file at the root of fsys, replacing a locale of
// the same code. A locale must have the same keys and placeholders as en-US,
// so a message never renders with a missing value.
func Register(fsys fs.FS) error {
	seed()
	return register(fsys)
}

func register(fsys fs.FS) error {
	names, err := fs.Glob(fsys, "*.json")
	if err != nil {
		return errors.Wrap(err, "failed to list locale files")
	}

	parsed := make([]*entry, 0, len(names))

	for _, name := range names {
		e, err := parse(fsys, name)
		if err != nil {
			return err
		}

		parsed = append(parsed, e)
	}

	mu.Lock()
	defer mu.Unlock()

	// en-US is checked against itself only when it is first added.
	reference := locales[Fallback]

	for _, e := range parsed {
		if e.locale.Code == Fallback && reference == nil {
			reference = e
		}
	}

	if reference == nil {
		return errors.Errorf("locale %s must be registered first", Fallback)
	}

	for _, e := range parsed {
		if err := sameShape(reference, e); err != nil {
			return err
		}
	}

	for _, e := range parsed {
		locales[e.locale.Code] = e
	}

	return nil
}

func parse(fsys fs.FS, name string) (*entry, error) {
	data, err := fs.ReadFile(fsys, name)
	if err != nil {
		return nil, errors.Wrapf(err, "failed to read locale file %s", name)
	}

	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, errors.Wrapf(err, "failed to parse locale file %s", name)
	}

	code := strings.TrimSuffix(path.Base(name), ".json")

	nativeName, _ := raw[nativeNameKey].(string)
	if strings.TrimSpace(nativeName) == "" {
		return nil, errors.Errorf("locale %s: nativeName is required", code)
	}

	delete(raw, nativeNameKey)

	flat := map[string]string{}
	if err := flatten("", raw, flat); err != nil {
		return nil, errors.Wrapf(err, "locale %s", code)
	}

	return &entry{locale: Locale{Code: code, NativeName: nativeName, Messages: raw}, flat: flat}, nil
}

func flatten(prefix string, m map[string]any, out map[string]string) error {
	for k, v := range m {
		key := k
		if prefix != "" {
			key = prefix + "." + k
		}

		switch v := v.(type) {
		case string:
			out[key] = v
		case map[string]any:
			if err := flatten(key, v, out); err != nil {
				return err
			}
		default:
			return errors.Errorf("%s must be a string or an object", key)
		}
	}

	return nil
}

func sameShape(reference, e *entry) error {
	for key, text := range reference.flat {
		other, ok := e.flat[key]
		if !ok {
			return errors.Errorf("locale %s: missing %s", e.locale.Code, key)
		}

		if !sameSet(placeholders(text), placeholders(other)) {
			return errors.Errorf("locale %s: %s must use the placeholders of %s", e.locale.Code, key, Fallback)
		}
	}

	for key := range e.flat {
		if _, ok := reference.flat[key]; !ok {
			return errors.Errorf("locale %s: %s is not in %s", e.locale.Code, key, Fallback)
		}
	}

	return nil
}

func placeholders(text string) map[string]bool {
	set := map[string]bool{}
	for _, m := range placeholder.FindAllStringSubmatch(text, -1) {
		set[m[1]] = true
	}

	return set
}

func sameSet(a, b map[string]bool) bool {
	if len(a) != len(b) {
		return false
	}

	for k := range a {
		if !b[k] {
			return false
		}
	}

	return true
}

// Has reports whether code is a registered locale.
func Has(code string) bool {
	seed()
	mu.RLock()
	defer mu.RUnlock()

	_, ok := locales[code]

	return ok
}

// Resolve returns code if it is registered and the fallback otherwise.
func Resolve(code string) string {
	if Has(code) {
		return code
	}

	return Fallback
}

// Lookup renders key in locale, or in the fallback when locale is not
// registered, replacing each {{name}} with vars[name].
func Lookup(locale, key string, vars map[string]string) (string, bool) {
	seed()
	mu.RLock()
	e, ok := locales[locale]

	if !ok {
		e = locales[Fallback]
	}
	mu.RUnlock()

	text, ok := e.flat[key]
	if !ok {
		return "", false
	}

	return placeholder.ReplaceAllStringFunc(text, func(m string) string {
		return vars[placeholder.FindStringSubmatch(m)[1]]
	}), true
}

// Locales lists the registered locales sorted by code.
func Locales() []Locale {
	seed()
	mu.RLock()
	defer mu.RUnlock()

	list := make([]Locale, 0, len(locales))
	for _, e := range locales {
		list = append(list, e.locale)
	}

	sort.Slice(list, func(i, j int) bool { return list[i].Code < list[j].Code })

	return list
}
