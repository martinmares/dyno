package markdown_test

import (
	"strings"
	"testing"

	"github.com/mares/dyno/internal/markdown"
)

func TestRendererSupportsNestedMkDocsAdmonitions(t *testing.T) {
	r, err := markdown.NewRenderer()
	if err != nil {
		t.Fatal(err)
	}

	src := `# Chyby a logování ^4.1.8^

???+ failure "Aplikace musí logovat"
    * aktivity administrátorů aplikace
    * bezpečnostní události

    **Povinné události:**

    !!! info "**Bude součástí produktu** :star:"
        Včetně vnořeného obsahu.

Text za blokem.
`
	res, err := r.RenderString(src)
	if err != nil {
		t.Fatal(err)
	}

	for _, expected := range []string{
		`<sup>4.1.8</sup>`,
		`class="callout callout-danger mkdocs-admonition mkdocs-admonition-failure mkdocs-details" open`,
		`Aplikace musí logovat`,
		`<li>aktivity administrátorů aplikace</li>`,
		`class="callout callout-info mkdocs-admonition mkdocs-admonition-info"`,
		`<strong>Bude součástí produktu</strong> ⭐`,
		`Včetně vnořeného obsahu.`,
		`Text za blokem.`,
	} {
		if !strings.Contains(res.HTML, expected) {
			t.Fatalf("expected %q in rendered HTML, got: %s", expected, res.HTML)
		}
	}
	if strings.Contains(res.HTML, `sup418sup`) {
		t.Fatalf("superscript markup must not leak into the heading ID: %s", res.HTML)
	}
	if !strings.Contains(res.HTML, `id="chyby-a-logovn-418"`) {
		t.Fatalf("expected clean heading ID, got: %s", res.HTML)
	}
}

func TestRendererSupportsClosedMkDocsDetailsAndDefaultTitle(t *testing.T) {
	r, err := markdown.NewRenderer()
	if err != nil {
		t.Fatal(err)
	}

	res, err := r.RenderString("??? note\n    Hidden by default.\n")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.HTML, `mkdocs-admonition-note mkdocs-details"`) {
		t.Fatalf("expected details block, got: %s", res.HTML)
	}
	if strings.Contains(res.HTML, `mkdocs-details" open`) {
		t.Fatalf("expected details block to be closed by default, got: %s", res.HTML)
	}
	if !strings.Contains(res.HTML, `<span>Note</span>`) {
		t.Fatalf("expected default title, got: %s", res.HTML)
	}
}

func TestRendererOmitsEmptyMkDocsAdmonitionBody(t *testing.T) {
	r, err := markdown.NewRenderer()
	if err != nil {
		t.Fatal(err)
	}

	res, err := r.RenderString(`!!! danger "Custom development"`)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(res.HTML, `mkdocs-admonition-body`) {
		t.Fatalf("empty admonition must render as a title bar only, got: %s", res.HTML)
	}
}

func TestRendererEndsMkDocsBlockBeforeFollowingParagraph(t *testing.T) {
	r, err := markdown.NewRenderer()
	if err != nil {
		t.Fatal(err)
	}

	src := `???+ danger "Endpointy obecně"
    Žádná z mikro-služeb ` + "`TSM`" + ` nevolá externí službu.

Na grafu je naznačen ` + "`datový tok`" + ` do ` + "`OpenShift`" + ` clusteru a další **klíčové** služby.
`
	res, err := r.RenderString(src)
	if err != nil {
		t.Fatal(err)
	}
	for _, expected := range []string{
		`Žádná z mikro-služeb <code>TSM</code> nevolá externí službu.`,
		`<p>Na grafu je naznačen <code>datový tok</code> do <code>OpenShift</code> clusteru a další <strong>klíčové</strong> služby.</p>`,
	} {
		if !strings.Contains(res.HTML, expected) {
			t.Fatalf("expected %q after MkDocs block boundary, got: %s", expected, res.HTML)
		}
	}
}

func TestRendererLeavesMkDocsInlineSyntaxInsideCode(t *testing.T) {
	r, err := markdown.NewRenderer()
	if err != nil {
		t.Fatal(err)
	}

	src := "Outside ^4.1.8^ :warning:.\n\nInline `^4.1.8^ :star:`.\n\n```text\n^4.1.8^ :star:\n```\n"
	res, err := r.RenderString(src)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.HTML, `Outside <sup>4.1.8</sup> ⚠️.`) {
		t.Fatalf("expected inline syntax outside code to render, got: %s", res.HTML)
	}
	if !strings.Contains(res.HTML, `<code>^4.1.8^ :star:</code>`) {
		t.Fatalf("expected inline code to remain unchanged, got: %s", res.HTML)
	}
	if strings.Count(res.HTML, `<sup>4.1.8</sup>`) != 1 {
		t.Fatalf("expected fenced code to remain unchanged, got: %s", res.HTML)
	}
}

func TestRendererGitHubAlertsConsumeMarkerLineBreak(t *testing.T) {
	r, err := markdown.NewRenderer()
	if err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"NOTE", "INFO", "TIP", "IMPORTANT", "WARNING", "WARN", "CAUTION", "DANGER", "QUESTION"} {
		t.Run(kind, func(t *testing.T) {
			res, err := r.RenderString("> [!" + kind + "]\n> First line.\n> Second line.\n>\n> Another paragraph.\n")
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(res.HTML, `<div class="callout-body"><p>First line.<br>`) {
				t.Fatalf("expected body to start with text and preserve its line break, got: %s", res.HTML)
			}
			if !strings.Contains(res.HTML, "Second line.</p>") || !strings.Contains(res.HTML, "<p>Another paragraph.</p>") {
				t.Fatalf("expected remaining body content to be preserved, got: %s", res.HTML)
			}
		})
	}
}

func TestRendererSupportsGitHubAlertTypesAndWarnAlias(t *testing.T) {
	r, err := markdown.NewRenderer()
	if err != nil {
		t.Fatal(err)
	}

	res, err := r.RenderString(`> [!IMPORTANT]
> This is important.

> [!CAUTION]
> Proceed carefully.

> [!WARN]
> This is a warning.

> [!QUESTION]
> Who owns this service?

!!! question
    What needs a decision?
`)
	if err != nil {
		t.Fatal(err)
	}
	for _, expected := range []string{
		`class="callout callout-important"`,
		`class="callout callout-danger"`,
		`class="callout callout-question"`,
		`class="callout callout-question mkdocs-admonition mkdocs-admonition-question"`,
		`class="callout-icon"`,
		`aria-hidden="true"`,
		`<span>Important</span>`,
		`<span>Caution</span>`,
		`<span>Warning</span>`,
		`<span>Question</span>`,
		`<p>Who owns this service?</p>`,
		`<p>What needs a decision?</p>`,
	} {
		if !strings.Contains(res.HTML, expected) {
			t.Fatalf("expected %q in GitHub alert output, got: %s", expected, res.HTML)
		}
	}
}
