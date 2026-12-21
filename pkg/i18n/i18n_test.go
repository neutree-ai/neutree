package i18n

import (
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testLocale = "xx-TEST"

// registerTest adds file as xx-TEST and removes it when the test ends.
func registerTest(t *testing.T, file string) error {
	t.Helper()
	t.Cleanup(func() {
		mu.Lock()
		delete(locales, testLocale)
		mu.Unlock()
	})

	return Register(fstest.MapFS{testLocale + ".json": {Data: []byte(file)}})
}

const validTestFile = `{
  "nativeName": "Test",
  "alert": {
    "reason": {
      "probe_failed": {"summary": "X {{endpoint}} {{workspace}}", "description": "X {{failures}} {{ last_error }}"},
      "gateway_unreachable": {"summary": "X", "description": "X {{failures}} {{last_error}}"}
    },
    "stale": "X {{ends_at}}"
  }
}`

func TestRegisteredLocalesMatchFallback(t *testing.T) {
	require.NoError(t, registerTest(t, validTestFile))

	var reference *entry

	mu.RLock()
	reference = locales[Fallback]
	all := make([]*entry, 0, len(locales))

	for _, e := range locales {
		all = append(all, e)
	}
	mu.RUnlock()

	require.NotNil(t, reference)

	for _, e := range all {
		assert.NotEmpty(t, e.locale.NativeName, e.locale.Code)
		assert.NoError(t, sameShape(reference, e))
	}
}

func TestRegisterAndLookup(t *testing.T) {
	require.NoError(t, registerTest(t, validTestFile))

	assert.True(t, Has(testLocale))
	assert.Equal(t, testLocale, Resolve(testLocale))
	assert.Equal(t, Fallback, Resolve("de-DE"))

	text, ok := Lookup(testLocale, "alert.reason.probe_failed.description", map[string]string{"failures": "3", "last_error": "boom"})
	assert.True(t, ok)
	assert.Equal(t, "X 3 boom", text)

	text, ok = Lookup("de-DE", "alert.stale", map[string]string{"ends_at": "T"})
	assert.True(t, ok)
	assert.Contains(t, text, "before T.")

	text, ok = Lookup(Fallback, "alert.reason.probe_failed.summary", nil)
	assert.True(t, ok)
	assert.Equal(t, "Endpoint / is unavailable", text)

	_, ok = Lookup(Fallback, "alert.reason.unknown.summary", nil)
	assert.False(t, ok)

	list := Locales()
	require.Len(t, list, 2)
	assert.Equal(t, Fallback, list[0].Code)
	assert.Equal(t, "English", list[0].NativeName)
	assert.NotContains(t, list[0].Messages, nativeNameKey)
	assert.Equal(t, testLocale, list[1].Code)
}

func TestRegisterRejectsMismatch(t *testing.T) {
	cases := map[string]string{
		"no nativeName":      `{"alert": {}}`,
		"missing key":        `{"nativeName": "T", "alert": {"stale": "{{ends_at}}"}}`,
		"not JSON":           `{`,
		"non-string message": `{"nativeName": "T", "alert": {"stale": 1}}`,
		"wrong placeholder": `{"nativeName": "T", "alert": {"stale": "{{when}}",
			"reason": {"probe_failed": {"summary": "{{endpoint}} {{workspace}}", "description": "{{failures}} {{last_error}}"},
			"gateway_unreachable": {"summary": "X", "description": "{{failures}} {{last_error}}"}}}}`,
		"extra key": `{"nativeName": "T", "alert": {"stale": "{{ends_at}}", "extra": "x",
			"reason": {"probe_failed": {"summary": "{{endpoint}} {{workspace}}", "description": "{{failures}} {{last_error}}"},
			"gateway_unreachable": {"summary": "X", "description": "{{failures}} {{last_error}}"}}}}`,
	}

	for name, file := range cases {
		t.Run(name, func(t *testing.T) {
			assert.Error(t, registerTest(t, file))
			assert.False(t, Has(testLocale))
		})
	}
}
