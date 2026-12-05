package gitops

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var (
	dgA = "sha256:" + strings.Repeat("a1", 32) // last known good
	dgB = "sha256:" + strings.Repeat("b2", 32) // the bad release
	dgC = "sha256:" + strings.Repeat("c3", 32)
)

const apiTag = "- name: ghcr.io/example/storefront-api\n    newTag: \"8583a3a\""

// An image pinned by digest only (kustomize `images:` entry with `digest`, no `newTag`): the rollback puts the digest
// back to the previous known-good one — from the repository history, checked against the platform's record, whose
// versions are digests too (the part after @ of the running image).
func TestRollbackDigestPinned(t *testing.T) {
	good := "- name: ghcr.io/example/storefront-api\n    digest: " + dgA
	bad := "- name: ghcr.io/example/storefront-api\n    digest: " + dgB
	for _, c := range []struct {
		name string
		kv   []any
		src  string
	}{
		{"record", []any{"from", dgB, "to", dgA, TrackField, "mitigation"}, "和平台的上线记录一致"},
		{"history only", nil, "git 历史"},
	} {
		t.Run(c.name, func(t *testing.T) {
			wd := gitRepo(t, [3]string{prodKust, apiTag, good}, [3]string{prodKust, good, bad})
			files, sum, err := Apply(wd, target("storefront-prod", "api"), rollback(c.kv...))
			if err != nil {
				t.Fatal(err)
			}
			b, _ := os.ReadFile(filepath.Join(wd, prodKust))
			if strings.Join(files, ",") != prodKust || !strings.Contains(string(b), "digest: "+dgA+"  # remedy: ") ||
				strings.Contains(string(b), dgB) || strings.Contains(string(b), "newTag: \"8583a3a\"\n  - name: ghcr.io/example/storefront-api\n    newTag") {
				t.Fatalf("%v\n%s", files, b)
			}
			if strings.Count(string(b), "newTag") != 1 { // only the web image's; no tag added to the api entry
				t.Fatalf("a tag was added:\n%s", b)
			}
			if !strings.Contains(sum, "@"+dgB+" → @"+dgA) || !strings.Contains(sum, c.src) || strings.Contains(sum, "||") {
				t.Errorf("summary %q", sum)
			}
			if out := build(t, filepath.Join(wd, "storefront/overlays/prod")); out != "" && !strings.Contains(out, "image: ghcr.io/example/storefront-api@"+dgA) {
				t.Fatalf("render:\n%s", out)
			}
		})
	}
	// the workload's own `image:` is written repo@sha256:… (the overlay pins a newer digest): same rollback
	t.Run("image field with digest", func(t *testing.T) {
		wd := gitRepo(t,
			[3]string{"storefront/base/api.yaml", "image: ghcr.io/example/storefront-api\n", "image: ghcr.io/example/storefront-api@" + dgC + "\n"},
			[3]string{prodKust, apiTag, good}, [3]string{prodKust, good, bad})
		if _, sum, err := Apply(wd, target("storefront-prod", "api"), rollback("from", dgB, "to", dgA)); err != nil || !strings.Contains(sum, "@"+dgB+" → @"+dgA) {
			t.Fatalf("%v %s", err, sum)
		}
		if out := build(t, filepath.Join(wd, "storefront/overlays/prod")); out != "" && !strings.Contains(out, "image: ghcr.io/example/storefront-api@"+dgA) {
			t.Fatalf("render:\n%s", out)
		}
	})
	// pinned by digest, but the record names a tag: changing the tag would not change the image → refused
	t.Run("digest pinned, record tag", func(t *testing.T) {
		wd := workdir(t) // no history: the record alone decides
		b, _ := os.ReadFile(filepath.Join(wd, prodKust))
		_ = os.WriteFile(filepath.Join(wd, prodKust), []byte(strings.Replace(string(b), apiTag, "- name: ghcr.io/example/storefront-api\n    newTag: \"9999999\"\n    digest: "+dgB, 1)), 0o644)
		if _, _, err := Apply(wd, target("storefront-prod", "api"), rollback("from", dgB, "to", "1111111")); err == nil || !strings.Contains(err.Error(), "digest 固定") {
			t.Fatalf("want refusal, got %v", err)
		}
	})
	// a digest the history never had is refused like an unknown tag
	t.Run("unknown digest", func(t *testing.T) {
		wd := gitRepo(t, [3]string{prodKust, apiTag, good}, [3]string{prodKust, good, bad})
		if _, _, err := Apply(wd, target("storefront-prod", "api"), rollback("from", dgB, "to", dgC)); err == nil || !strings.Contains(err.Error(), "对不上") {
			t.Fatalf("want refusal, got %v", err)
		}
	})
}

// Control: a tag-pinned entry rolls back its tag as before and gets no digest.
func TestRollbackTagPinnedControl(t *testing.T) {
	wd := gitRepo(t,
		[3]string{prodKust, apiTag, "- name: ghcr.io/example/storefront-api\n    newTag: \"1111111\""},
		[3]string{prodKust, "- name: ghcr.io/example/storefront-api\n    newTag: \"1111111\"", apiTag},
	)
	_, sum, err := Apply(wd, target("storefront-prod", "api"), rollback("from", "8583a3a", "to", "1111111"))
	if err != nil || !strings.Contains(sum, "8583a3a → 1111111") {
		t.Fatalf("%v %s", err, sum)
	}
	b, _ := os.ReadFile(filepath.Join(wd, prodKust))
	if strings.Contains(string(b), "digest") || !strings.Contains(string(b), `newTag: "1111111"  # remedy: `) {
		t.Fatalf("%s", b)
	}
	// a tag-pinned entry with a digest record: the file does not hold that version → refused
	if _, _, err := Apply(gitRepo(t), target("storefront-prod", "api"), rollback("from", dgB, "to", dgA)); err == nil || !strings.Contains(err.Error(), "已经有人改过") {
		t.Fatalf("want refusal, got %v", err)
	}
}

// Helm: the template reads a digest key (repository@digest) that values-<env> sets, or one key with the whole
// reference; the rollback puts the previous digest / reference back.
func TestRollbackHelmDigest(t *testing.T) {
	vals := "storefront/worker/values-prod.yaml"
	tpl := "storefront/worker/chart/templates/deployment.yaml"
	tagLine := `image: "{{ .Values.image.repository }}:{{ required "image.tag (values-<env>.yaml)" .Values.image.tag }}"`
	t.Run("digest key", func(t *testing.T) {
		wd := gitRepo(t,
			[3]string{tpl, tagLine, `image: "{{ .Values.image.repository }}@{{ .Values.image.digest }}"`},
			[3]string{vals, `tag: "c02473d"`, `digest: "` + dgA + `"`},
			[3]string{vals, `digest: "` + dgA + `"`, `digest: "` + dgB + `"`},
		)
		_, sum, err := Apply(wd, target("storefront-prod", "worker"), rollback("from", dgB, "to", dgA))
		if err != nil || !strings.Contains(sum, dgB+" → "+dgA) {
			t.Fatalf("%v %s", err, sum)
		}
		b, _ := os.ReadFile(filepath.Join(wd, vals))
		if !strings.Contains(string(b), `digest: "`+dgA+`"  # remedy: `) {
			t.Fatalf("%s", b)
		}
		// the record names a tag for a digest key: refused
		if _, _, err := Apply(wd, target("storefront-prod", "worker"), rollback("to", "b9e57e4")); err == nil {
			t.Fatal("tag record on a digest key accepted")
		}
	})
	t.Run("whole reference", func(t *testing.T) {
		wd := gitRepo(t,
			[3]string{tpl, tagLine, `image: "{{ .Values.image }}"`},
			[3]string{vals, "image:\n  repository: ghcr.io/example/storefront-worker\n  tag: \"c02473d\"", "image: \"ghcr.io/example/storefront-worker@" + dgA + "\""},
			[3]string{vals, dgA, dgB},
		)
		_, sum, err := Apply(wd, target("storefront-prod", "worker"), rollback("from", dgB, "to", dgA))
		if err != nil || !strings.Contains(sum, "ghcr.io/example/storefront-worker@"+dgB+" → ghcr.io/example/storefront-worker@"+dgA) {
			t.Fatalf("%v %s", err, sum)
		}
		b, _ := os.ReadFile(filepath.Join(wd, vals))
		if !strings.Contains(string(b), `image: "ghcr.io/example/storefront-worker@`+dgA+`"  # remedy: `) {
			t.Fatalf("%s", b)
		}
	})
}
