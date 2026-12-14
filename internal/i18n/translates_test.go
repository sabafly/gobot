package i18n

import (
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/disgoorg/disgo/discord"
)

func loadTestLocales(t *testing.T, files map[string]string) {
	t.Helper()
	origLocales := globalLocales
	origDefault := defaultLocale
	t.Cleanup(func() {
		globalLocales = origLocales
		defaultLocale = origDefault
		componentTemplateCache.Clear()
	})

	dir := t.TempDir()
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatalf("failed to write fixture %s: %v", name, err)
		}
	}
	if err := LoadLocales(dir); err != nil {
		t.Fatalf("LoadLocales failed: %v", err)
	}
}

func TestTranslateText_PrecompileAndFastPath(t *testing.T) {
	loadTestLocales(t, map[string]string{
		"default.yml": `locale: ja
strings:
  static.greeting: "こんにちは"
  param.hello: "こんにちは、{{.name}}！"
  param.math: "{{add .a .b}}|{{sub .a .b}}|{{mul .a .b}}|{{div .a .b}}"
  param.invalid: "broken {{.unclosed"
  fallback.default_only: "デフォルトのみ"
  fallback.en_us_only: "デフォルト版"
`,
		"en-US.yml": `locale: en-US
strings:
  static.greeting: "Hello"
  fallback.en_us_only: "US English"
`,
		"en-GB.yml": `locale: en-GB
strings:
  static.greeting: "Cheerio"
`,
	})

	t.Run("StaticFastPath", func(t *testing.T) {
		if got := TranslateText(discord.LocaleJapanese, "static.greeting"); got != "こんにちは" {
			t.Fatalf("got %q, want %q", got, "こんにちは")
		}
		if got := TranslateText(discord.LocaleEnglishUS, "static.greeting"); got != "Hello" {
			t.Fatalf("got %q, want %q", got, "Hello")
		}
	})

	t.Run("ParameterizedAndMathHelpers", func(t *testing.T) {
		got := TranslateText(discord.LocaleJapanese, "param.hello", map[string]any{"name": "Alice"})
		if got != "こんにちは、Alice！" {
			t.Fatalf("got %q, want %q", got, "こんにちは、Alice！")
		}

		mathGot := TranslateText(discord.LocaleJapanese, "param.math", map[string]any{"a": 10.0, "b": 4.0})
		if mathGot != "14|6|40|2.5" {
			t.Fatalf("got %q, want %q", mathGot, "14|6|40|2.5")
		}
	})

	t.Run("MissingKeyOptionFallsBackToKey", func(t *testing.T) {
		got := TranslateText(discord.LocaleJapanese, "param.hello", map[string]any{"other": "val"})
		if got != "param.hello" {
			t.Fatalf("expected fallback to key %q on missing template key, got %q", "param.hello", got)
		}
	})

	t.Run("ParseErrorStoredAtLoadAndFallsBackToKey", func(t *testing.T) {
		got := TranslateText(discord.LocaleJapanese, "param.invalid", map[string]any{"unclosed": "x"})
		if got != "param.invalid" {
			t.Fatalf("expected fallback to key %q on parse error, got %q", "param.invalid", got)
		}
	})

	t.Run("FallbackChainEnGBToEnUSToDefaultToKey", func(t *testing.T) {
		if got := TranslateText(discord.LocaleEnglishGB, "static.greeting"); got != "Cheerio" {
			t.Fatalf("en-GB direct lookup: got %q, want %q", got, "Cheerio")
		}
		if got := TranslateText(discord.LocaleEnglishGB, "fallback.en_us_only"); got != "US English" {
			t.Fatalf("en-GB -> en-US fallback: got %q, want %q", got, "US English")
		}
		if got := TranslateText(discord.LocaleEnglishGB, "fallback.default_only"); got != "デフォルトのみ" {
			t.Fatalf("en-GB -> default fallback: got %q, want %q", got, "デフォルトのみ")
		}
		if got := TranslateText(discord.LocaleUnknown, "static.greeting"); got != "こんにちは" {
			t.Fatalf("LocaleUnknown -> default fallback: got %q, want %q", got, "こんにちは")
		}
		if got := TranslateText(discord.LocaleEnglishGB, "does.not.exist"); got != "does.not.exist" {
			t.Fatalf("missing key fallback: got %q, want %q", got, "does.not.exist")
		}
	})
}

func TestMapContext_replaceText_CacheAndFastPath(t *testing.T) {
	componentTemplateCache.Clear()
	t.Cleanup(func() { componentTemplateCache.Clear() })

	ctx := BuildContext().WithText("name", "Alice").WithText("count", "42")

	t.Run("EmptyAndStaticFastPath", func(t *testing.T) {
		if got := ctx.replaceText(""); got != "" {
			t.Fatalf("got %q, want empty string", got)
		}
		if got := ctx.replaceText("Plain static label"); got != "Plain static label" {
			t.Fatalf("got %q, want %q", got, "Plain static label")
		}
		if _, cached := componentTemplateCache.Load("Plain static label"); cached {
			t.Fatal("static text should not be stored in componentTemplateCache")
		}
	})

	t.Run("ParameterizedCachedAndErrors", func(t *testing.T) {
		tmplText := "Hello {{.name}} ({{.count}})"
		if got := ctx.replaceText(tmplText); got != "Hello Alice (42)" {
			t.Fatalf("got %q, want %q", got, "Hello Alice (42)")
		}
		if _, cached := componentTemplateCache.Load(tmplText); !cached {
			t.Fatal("expected parameterized template to be cached")
		}
		// Second call with different context reuses cached template cleanly.
		ctx2 := BuildContext().WithText("name", "Bob").WithText("count", "7")
		if got := ctx2.replaceText(tmplText); got != "Hello Bob (7)" {
			t.Fatalf("got %q, want %q", got, "Hello Bob (7)")
		}

		// Missing key falls back to original text.
		missingTmpl := "Hello {{.missing}}"
		if got := ctx.replaceText(missingTmpl); got != missingTmpl {
			t.Fatalf("expected fallback to %q on missing key, got %q", missingTmpl, got)
		}

		// Parse error falls back to original text.
		badTmpl := "Bad {{.unclosed"
		if got := ctx.replaceText(badTmpl); got != badTmpl {
			t.Fatalf("expected fallback to %q on parse error, got %q", badTmpl, got)
		}
	})

	t.Run("LoadLocalesResetsComponentTemplateCache", func(t *testing.T) {
		tmplText := "Cached before reload: {{.name}}"
		_ = ctx.replaceText(tmplText)
		if _, cached := componentTemplateCache.Load(tmplText); !cached {
			t.Fatal("expected template to be cached before LoadLocales")
		}
		loadTestLocales(t, map[string]string{
			"default.yml": "locale: ja\nstrings:\n  k: v\n",
		})
		if _, cached := componentTemplateCache.Load(tmplText); cached {
			t.Fatal("expected LoadLocales to clear componentTemplateCache")
		}
	})
}

func TestTranslateAndReplaceText_Concurrent(t *testing.T) {
	localesDir := filepath.Join("..", "..", "locales")
	if err := LoadLocales(localesDir); err != nil {
		t.Fatalf("LoadLocales failed: %v", err)
	}

	const goroutines = 16
	const iterations = 100
	var wg sync.WaitGroup
	wg.Add(goroutines)
	for g := range goroutines {
		go func(id int) {
			defer wg.Done()
			ctx := BuildContext().WithText("name", "User")
			for range iterations {
				if got := TranslateText(discord.LocaleJapanese, "command.currency.ranking.entry.you"); got == "" {
					t.Errorf("goroutine %d: empty static translation", id)
				}
				if got := TranslateText(discord.LocaleJapanese, "command.currency.ranking.entry", map[string]any{
					"rank":          id,
					"name":          "Alice",
					"points":        100,
					"currency_name": "Coins",
				}); got == "command.currency.ranking.entry" {
					t.Errorf("goroutine %d: parameterized translation failed", id)
				}
				if got := ctx.replaceText("Static text"); got != "Static text" {
					t.Errorf("goroutine %d: unexpected static replaceText %q", id, got)
				}
				if got := ctx.replaceText("Hello {{.name}}"); got != "Hello User" {
					t.Errorf("goroutine %d: unexpected parameterized replaceText %q", id, got)
				}
			}
		}(g)
	}
	wg.Wait()
}

func TestStaticLookupZeroAllocs(t *testing.T) {
	localesDir := filepath.Join("..", "..", "locales")
	if err := LoadLocales(localesDir); err != nil {
		t.Fatalf("LoadLocales failed: %v", err)
	}

	var sink string
	translateAllocs := testing.AllocsPerRun(100, func() {
		sink = TranslateText(discord.LocaleJapanese, "command.currency.ranking.entry.you")
	})
	if sink == "" {
		t.Fatal("expected non-empty translation")
	}
	if translateAllocs != 0 {
		t.Fatalf("expected 0 allocs/run for static TranslateText lookup, got %.2f", translateAllocs)
	}

	ctx := BuildContext().WithText("name", "Alice")
	replaceAllocs := testing.AllocsPerRun(100, func() {
		sink = ctx.replaceText("Static component label")
	})
	if sink != "Static component label" {
		t.Fatalf("unexpected replaceText output %q", sink)
	}
	if replaceAllocs != 0 {
		t.Fatalf("expected 0 allocs/run for static MapContext.replaceText, got %.2f", replaceAllocs)
	}
}

func BenchmarkTranslateText_Static(b *testing.B) {
	localesDir := filepath.Join("..", "..", "locales")
	if err := LoadLocales(localesDir); err != nil {
		b.Fatalf("LoadLocales failed: %v", err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	var sink string
	for b.Loop() {
		sink = TranslateText(discord.LocaleJapanese, "command.currency.ranking.entry.you")
	}
	_ = sink
}

func BenchmarkTranslateText_Parameterized(b *testing.B) {
	localesDir := filepath.Join("..", "..", "locales")
	if err := LoadLocales(localesDir); err != nil {
		b.Fatalf("LoadLocales failed: %v", err)
	}
	args := map[string]any{
		"rank":          1,
		"name":          "Alice",
		"points":        12345,
		"currency_name": "Coins",
	}
	b.ReportAllocs()
	b.ResetTimer()
	var sink string
	for b.Loop() {
		sink = TranslateText(discord.LocaleJapanese, "command.currency.ranking.entry", args)
	}
	_ = sink
}

func BenchmarkMapContext_replaceText_Static(b *testing.B) {
	ctx := BuildContext().WithText("name", "Alice")
	b.ReportAllocs()
	b.ResetTimer()
	var sink string
	for b.Loop() {
		sink = ctx.replaceText("Settings Panel Title")
	}
	_ = sink
}

func BenchmarkMapContext_replaceText_Parameterized(b *testing.B) {
	componentTemplateCache.Clear()
	ctx := BuildContext().
		WithText("guild_name", "TestGuild").
		WithText("guild_locale", "English (US) (en-US)")
	text := "## {{.guild_name}} Settings\n**Server Language**: {{.guild_locale}}"
	b.ReportAllocs()
	b.ResetTimer()
	var sink string
	for b.Loop() {
		sink = ctx.replaceText(text)
	}
	_ = sink
}
