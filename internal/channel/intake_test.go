package channel

import (
	"context"
	"reflect"
	"strings"
	"testing"

	gocfg "github.com/a840817a/sluice/internal/config"
	"github.com/a840817a/sluice/internal/errkind"
)

// TestIntake pins what each request becomes: the config that would be
// stored, or the field error the admin API shows. An edit's result is
// compared after Store.Update's merge, because that is what gets stored.
func TestIntake(t *testing.T) {
	const url = "http://example.com/live.mpd"
	off := BoolPtr(false)
	defaults := func(c Config) Config {
		c.SourceType, c.KeyMode = SourceDASH, KeyModePassthrough
		c.EnablePlayReady, c.EnableWidevine = off, off
		c.Enabled = true
		return c
	}
	create := func(req Config) func(*testing.T) (Config, error) {
		return func(*testing.T) (Config, error) { return intakeCreate(req) }
	}
	edit := func(req, stored Config) func(*testing.T) (Config, error) {
		return func(t *testing.T) (Config, error) {
			got, err := intakeEdit(req, stored)
			if err != nil {
				return Config{}, err
			}
			if got.ContentKeys != nil {
				t.Errorf("an edit passed on content keys: %d", len(got.ContentKeys))
			}
			return mergedOperatorConfig(got, stored, false), nil
		}
	}
	decrypt := Config{SourceURL: url, SourceType: SourceDASH, KeyMode: KeyModeDecrypt,
		ContentKeys: []string{testKeyA}, Enabled: true}

	type fieldErr struct {
		kind        errkind.Kind
		field, code string
		item        int
	}
	cases := []struct {
		name string
		run  func(*testing.T) (Config, error)
		want Config
		err  *fieldErr
	}{
		{name: "create fills defaults, enables, and is never VOD",
			run:  create(Config{SourceURL: url, IsVOD: true, Enabled: false, Title: "t"}),
			want: defaults(Config{SourceURL: url, Title: "t"})},
		{name: "create keeps explicit choices",
			run: create(Config{SourceURL: url, SourceType: SourceHLS, History: "window",
				EnableWidevine: BoolPtr(true)}),
			want: func() Config {
				c := defaults(Config{SourceURL: url})
				c.SourceType, c.History, c.EnableWidevine = SourceHLS, "window", BoolPtr(true)
				return c
			}()},
		// Each switch left out takes the default on its own: naming one does
		// not turn the other on with it.
		{name: "create with PlayReady alone leaves Widevine off",
			run: create(Config{SourceURL: url, EnablePlayReady: BoolPtr(true)}),
			want: func() Config {
				c := defaults(Config{SourceURL: url})
				c.EnablePlayReady = BoolPtr(true)
				return c
			}()},
		{name: "create keeps a decrypt channel's keys",
			run: create(Config{SourceURL: url, KeyMode: KeyModeDecrypt, ContentKeys: []string{testKeyA}}),
			want: func() Config {
				c := defaults(Config{SourceURL: url, ContentKeys: []string{testKeyA}})
				c.KeyMode = KeyModeDecrypt
				return c
			}()},
		{name: "unparsable url", run: create(Config{SourceURL: "::"}),
			err: &fieldErr{errkind.Invalid, "source_url", "invalid_url", 0}},
		{name: "file scheme", run: create(Config{SourceURL: "file:///etc/passwd"}),
			err: &fieldErr{errkind.Invalid, "source_url", "unsupported_scheme", 0}},
		{name: "empty url", run: create(Config{}),
			err: &fieldErr{errkind.Invalid, "source_url", "required", 0}},
		{name: "no host", run: create(Config{SourceURL: "http://"}),
			err: &fieldErr{errkind.Invalid, "source_url", "missing_host", 0}},
		{name: "unknown source type", run: create(Config{SourceURL: url, SourceType: "rtmp"}),
			err: &fieldErr{errkind.Invalid, "source_type", "invalid_value", 0}},
		{name: "unknown key mode", run: create(Config{SourceURL: url, KeyMode: "sample-aes"}),
			err: &fieldErr{errkind.Invalid, "key_mode", "invalid_value", 0}},
		{name: "keys on a passthrough channel",
			run: create(Config{SourceURL: url, ContentKeys: []string{testKeyA}}),
			err: &fieldErr{errkind.Invalid, "content_keys", "not_applicable", 0}},
		{name: "keys on an hls decrypt channel",
			run: create(Config{SourceURL: url, SourceType: SourceHLS, KeyMode: KeyModeDecrypt, ContentKeys: []string{testKeyA}}),
			err: &fieldErr{errkind.Invalid, "content_keys", "not_applicable", 0}},
		{name: "dash decrypt without keys", run: create(Config{SourceURL: url, KeyMode: KeyModeDecrypt}),
			err: &fieldErr{errkind.Invalid, "content_keys", "required", 0}},
		{name: "malformed second key",
			run: create(Config{SourceURL: url, KeyMode: KeyModeDecrypt, ContentKeys: []string{testKeyA, "0011:2233"}}),
			err: &fieldErr{errkind.Invalid, "content_keys", "malformed_key", 2}},
		{name: "repeated KID",
			run: create(Config{SourceURL: url, KeyMode: KeyModeDecrypt, ContentKeys: []string{testKeyA, testKeyB, testKeyAOtherValue}}),
			err: &fieldErr{errkind.Invalid, "content_keys", "duplicate_kid", 3}},

		{name: "edit keeps key mode, keys and IsVOD",
			run: edit(Config{SourceURL: "http://example.com/b.mpd", IsVOD: false, Enabled: false},
				Config{SourceURL: url, KeyMode: KeyModeDecrypt, ContentKeys: []string{testKeyA}, IsVOD: true, Enabled: true}),
			want: func() Config {
				c := defaults(Config{SourceURL: "http://example.com/b.mpd", ContentKeys: []string{testKeyA}, IsVOD: true})
				c.KeyMode = KeyModeDecrypt
				return c
			}()},
		{name: "edit ignores keys it sends",
			run: edit(Config{SourceURL: url, ContentKeys: []string{testKeyB}},
				Config{SourceURL: url, KeyMode: KeyModePassthrough, Enabled: true}),
			want: defaults(Config{SourceURL: url})},
		{name: "edit keeps the stored keys, not the ones it sends",
			run:  edit(Config{SourceURL: url, KeyMode: KeyModeDecrypt, ContentKeys: []string{testKeyB}}, decrypt),
			want: decrypt.withDefaults()},
		{name: "edit naming the default key mode of a channel stored without one",
			run: edit(Config{SourceURL: url, KeyMode: KeyModePassthrough}, Config{SourceURL: url, Enabled: true}),
			want: func() Config {
				c := defaults(Config{SourceURL: url})
				c.KeyMode = "" // the stored value, kept as it is
				return c
			}()},
		{name: "edit to another key mode",
			run: edit(Config{SourceURL: url, KeyMode: KeyModePassthrough}, decrypt),
			err: &fieldErr{errkind.Invalid, "key_mode", "fixed_at_creation", 0}},
		{name: "edit to an unknown key mode is fixed before it is unknown",
			run: edit(Config{SourceURL: url, KeyMode: "sample-aes"}, decrypt),
			err: &fieldErr{errkind.Invalid, "key_mode", "fixed_at_creation", 0}},
		{name: "edit with a bad url",
			run: edit(Config{SourceURL: "ftp://example.com/a.mpd"}, decrypt),
			err: &fieldErr{errkind.Invalid, "source_url", "unsupported_scheme", 0}},
		{name: "edit that strands a decrypt channel's keys",
			run: edit(Config{SourceURL: url, SourceType: SourceHLS}, decrypt),
			err: &fieldErr{errkind.Invalid, "source_type", "strands_keys", 0}},

		// The two codes the Manager reports around intake.
		{name: "create with a bad id",
			run: func(t *testing.T) (Config, error) {
				m := newTestManager(t, gocfg.Config{Store: gocfg.StoreConfig{DataDir: t.TempDir()}})
				return Config{}, m.Create(context.Background(), "no spaces", Config{SourceURL: url})
			},
			err: &fieldErr{errkind.Invalid, "id", "invalid_channel_id", 0}},
		{name: "adding a key whose KID the channel holds",
			run: func(t *testing.T) (Config, error) {
				m := newTestManager(t, gocfg.Config{Store: gocfg.StoreConfig{DataDir: t.TempDir()}})
				if err := m.store.Put("c", decrypt); err != nil {
					t.Fatal(err)
				}
				_, err := m.AddContentKeys(context.Background(), "c", []string{testKeyB, testKeyAOtherValue})
				return Config{}, err
			},
			err: &fieldErr{errkind.Conflict, "content_keys", "key_exists", 2}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := tc.run(t)
			if tc.err == nil {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if !reflect.DeepEqual(got, tc.want) {
					t.Errorf("config = %+v\nwant     %+v", got, tc.want)
				}
				return
			}
			e, ok := errkind.As(err)
			if !ok {
				t.Fatalf("error = %v, want a field error %+v", err, *tc.err)
			}
			if g := (fieldErr{e.Kind, e.Field, e.Code, e.Item}); g != *tc.err {
				t.Errorf("error %q = %+v, want %+v", err, g, *tc.err)
			}
			for _, k := range []string{testKeyA, testKeyB, testKeyAOtherValue} {
				if _, v, _ := strings.Cut(k, ":"); strings.Contains(err.Error(), v) {
					t.Errorf("error %q contains a key value", err)
				}
			}
		})
	}
}
