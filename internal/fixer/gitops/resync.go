package gitops

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/i18n"
	"gopkg.in/yaml.v3"
)

// OpResync (design §6.16): a live object drifted from what the repository declares (kubectl scale / edit / patch),
// and the repository is already right — the fix is to apply the declared state again. The plugin only writes git,
// so the change is a commit that makes the gitops controller re-apply the object: an annotation
// `remedy.io/resync: <proposal id>` on that object, as an inline strategic-merge patch in the environment's
// kustomization. On merge, an auto-syncing controller (Argo CD / Flux) syncs the new revision and puts every drifted
// field of the object back; with manual sync the reviewer syncs. Nothing else of the object changes (the annotation is
// on the object, not its pod template: no rollout). Only the platform proposes it, from its own drift check
// (kube_state + the rendered repository). Helm environments are refused (no generic place for an object annotation).
const OpResync = "resync"

// ResyncAnnotation: the annotation a resync writes.
const ResyncAnnotation = "remedy.io/resync"

var kindRe = regexp.MustCompile(`^[A-Z][A-Za-z0-9]{0,62}$`)

func resync(workdir string, target contract.Target, c contract.FixSpec) ([]string, string, error) {
	kind, _ := c.Fields["kind"].(string)
	name, _ := c.Fields["name"].(string)
	id, _ := c.Fields[ProposalField].(string)
	id = strings.Join(strings.Fields(id), " ")
	if !kindRe.MatchString(kind) || !dnsLabel(name) {
		return nil, "", refuse("resync 需要 fields.kind(如 Deployment)和 fields.name(got %q / %q)", kind, name)
	}
	for k := range c.Fields {
		if k != "kind" && k != "name" && k != "remove" && k != ProposalField && k != TrackField {
			return nil, "", refuse("resync 不接受字段 %s", k)
		}
	}
	remove, _ := c.Fields["remove"].(string) // fields set out of band that the repository does not declare
	var replace [2]string
	if remove != "" {
		var err error
		if replace, err = replaceAnnotation(); err != nil {
			return nil, "", err
		}
	}
	if c.Value != nil || c.Path != "" {
		return nil, "", refuse("resync 不接受 path / value")
	}
	if id == "" {
		id = "remedy"
	}
	loc, err := resolve(workdir, target.Namespace, target.Name)
	if err != nil {
		return nil, "", err
	}
	if loc.overlay == "" {
		return nil, "", refuse("%s 是 Helm 环境: resync 需要在 gitops 控制器里手工同步 %s/%s", loc.env, kind, name)
	}
	// the object must be one this environment declares (its apiVersion from the rendering)
	objs, src, err := renderEnv(workdir, loc)
	if err != nil {
		return nil, "", refuse("渲染 %s 失败, 确认不了 %s/%s 是这个环境声明的对象: %v", loc.overlay, kind, name, err)
	}
	apiVersion := ""
	for _, o := range objs {
		md, _ := o["metadata"].(map[string]any)
		if k, _ := o["kind"].(string); k == kind && md["name"] == name {
			apiVersion, _ = o["apiVersion"].(string)
		}
	}
	if apiVersion == "" {
		return nil, "", refuse("%s 的结果里没有 %s/%s: 仓库没有声明它, 重新同步恢复不了", src, kind, name)
	}
	kustRel := kustomizationFile(workdir, loc.overlay)
	if kustRel == "" {
		return nil, "", refuse("%s 没有 kustomization.yaml", loc.overlay)
	}
	kd, err := loadDoc(filepath.Join(workdir, kustRel))
	if err != nil {
		return nil, "", err
	}
	note := "remedy: " + id
	// an earlier resync of the same object: give its annotation the new value (a new revision is what makes the
	// controller sync again)
	if k, v := pair(kd.root, "patches"); k != nil && v.Kind == yaml.SequenceNode && !flow(v) {
		for _, it := range v.Content {
			p := str(it, "patch")
			if !strings.Contains(p, ResyncAnnotation) || !strings.Contains(p, "kind: "+kind+"\n") || !strings.Contains(p, "name: "+name+"\n") {
				continue
			}
			for i := it.Line - 1; i < len(kd.lines) && i < endLine(it)+1; i++ {
				if l := kd.lines[i]; strings.Contains(l, ResyncAnnotation+":") {
					indent := l[:len(l)-len(strings.TrimLeft(l, " "))]
					kd.lines[i] = fmt.Sprintf("%s%s: %q", indent, ResyncAnnotation, id)
					if remove != "" && !strings.Contains(p, replace[0]+":") {
						if err := kd.insert(i+1, fmt.Sprintf("%s%s: %q", indent, replace[0], replace[1])); err != nil {
							return nil, "", err
						}
						i++
					}
				}
				if l := kd.lines[i]; strings.Contains(l, "- patch: |") {
					head, _, _ := strings.Cut(l, "#")
					kd.lines[i] = strings.TrimRight(head, " ") + "  # " + note
				}
			}
			if err := kd.parse(); err != nil {
				return nil, "", err
			}
			return saveResync(workdir, kd, kustRel, loc, kind, name, removeNote(remove, replace))
		}
	}
	item := []string{
		"- patch: |-  # " + note,
		"    apiVersion: " + apiVersion,
		"    kind: " + kind,
		"    metadata:",
		"      name: " + name,
		"      annotations:",
		fmt.Sprintf("        %s: %q", ResyncAnnotation, id),
	}
	if remove != "" {
		item = append(item, fmt.Sprintf("        %s: %q", replace[0], replace[1]))
	}
	k, v := pair(kd.root, "patches")
	switch {
	case k == nil:
		lines := []string{"patches:"}
		for _, s := range item {
			lines = append(lines, "  "+s)
		}
		err = kd.insert(kd.lastContentLine(), lines...)
	case v.Kind != yaml.SequenceNode || (flow(v) && len(v.Content) > 0):
		return nil, "", refuse("%s 的 patches 不是块状列表;需要人加 resync", kustRel)
	case len(v.Content) == 0:
		line := kd.lines[k.Line-1]
		kd.lines[k.Line-1] = line[:col(line, k.Column)] + "patches:"
		var lines []string
		for _, s := range item {
			lines = append(lines, strings.Repeat(" ", k.Column-1+2)+s)
		}
		err = kd.insert(k.Line, lines...)
	default:
		first := kd.lines[v.Content[0].Line-1]
		dash := strings.Repeat(" ", len(first)-len(strings.TrimLeft(first, " ")))
		var lines []string
		for _, s := range item {
			lines = append(lines, dash+s)
		}
		err = kd.insert(endLine(v), lines...)
	}
	if err != nil {
		return nil, "", err
	}
	return saveResync(workdir, kd, kustRel, loc, kind, name, removeNote(remove, replace))
}

func removeNote(remove string, replace [2]string) string {
	if remove == "" {
		return ""
	}
	return i18n.T("gx.resync-remove", strings.ReplaceAll(remove, "+", ", "), replace[0]+": "+replace[1])
}

func saveResync(workdir string, kd *doc, kustRel string, loc *location, kind, name, extra string) ([]string, string, error) {
	if err := kd.save(); err != nil {
		return nil, "", err
	}
	note, err := Validate(workdir, loc) // dry-run: the environment still renders
	if err != nil {
		return nil, "", err
	}
	return []string{kustRel}, i18n.T("gx.resync", loc.app.Dir, loc.env, kind, name, kustRel) + extra + note, nil
}

// EnvReplaceAnnotation: the annotation that makes this environment's applier REPLACE an object on its next sync
// ("key: value"; default Argo CD's sync option Replace=true). A resync that must remove fields set out of band adds
// it: a server-side-apply sync keeps fields another manager owns, so re-applying alone leaves them in place.
const EnvReplaceAnnotation = "REMEDY_GITOPS_REPLACE_ANNOTATION"

// DefaultReplaceAnnotation: Argo CD's per-object sync option.
const DefaultReplaceAnnotation = "argocd.argoproj.io/sync-options: Replace=true"

var annKeyRe = regexp.MustCompile(`^([a-z0-9]([-a-z0-9.]*[a-z0-9])?/)?[A-Za-z0-9]([-A-Za-z0-9_.]*[A-Za-z0-9])?$`)

func replaceAnnotation() ([2]string, error) {
	v := strings.TrimSpace(os.Getenv(EnvReplaceAnnotation))
	if v == "" {
		v = DefaultReplaceAnnotation
	}
	k, val, ok := strings.Cut(v, ":")
	k, val = strings.TrimSpace(k), strings.TrimSpace(val)
	if !ok || !annKeyRe.MatchString(k) || val == "" || strings.ContainsAny(val, "\n\"") {
		return [2]string{}, refuse("%s 必须是 \"<annotation key>: <value>\"(got %q)", EnvReplaceAnnotation, v)
	}
	return [2]string{k, val}, nil
}
