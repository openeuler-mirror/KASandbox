package providers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/e2b/e2b-webhook/provider"
)

const (
	annCubeTemplate = "cube.dev/template-id"
	annCubeVCPU     = "cube.dev/vcpu"
	annCubeRAM      = "cube.dev/ram-mb"
	annCubeDisk     = "cube.dev/disk-mb"
	annCubeImage    = "cube.dev/image"
	annCubeCommand  = "cube.dev/command"
	annCubeArgs     = "cube.dev/args"
	annE2BTeamID    = "e2b.dev/team-id"

	// nilTeamID is a real UUID meaning "no team". Cube templates are not
	// scoped by team, but pause-snapshot requires team_id to be a UUID.
	nilTeamID = "00000000-0000-0000-0000-000000000000"
)

// CubeProvider 把模板解析成 cube.dev/* 注解。
// 注解里已经有 template-id、vcpu、ram-mb、disk-mb 时不再请求 CubeAPI。
type CubeProvider struct {
	apiURL string
	teamID string
	client *http.Client
}

// NewCubeProvider 创建 cube Provider。apiURL 为空时只接受调用方已经写好的规格注解。
// team 取 CUBE_TEAM_ID：须为 UUID，否则暂停时回退到零 UUID。
func NewCubeProvider(apiURL string) *CubeProvider {
	return &CubeProvider{
		apiURL: strings.TrimRight(strings.TrimSpace(apiURL), "/"),
		teamID: strings.TrimSpace(os.Getenv("CUBE_TEAM_ID")),
		client: &http.Client{Timeout: 5 * time.Second},
	}
}

func (p *CubeProvider) Name() string    { return "cube" }
func (p *CubeProvider) Handler() string { return "cube" }

// Resolve 产出 cube.dev/*，并写入 sandbox.cri/backend 与 sandbox.cri/template。
// 用户仍须手填附录 C（image/command|args/rootfs）；本 Provider 只补 vcpu/ram/disk/team。
//
// disk-mb / ram-mb / vcpu 必须与模板完全相等，否则 cubelet 会 resize 失败或晚失败。
// resolve 当前只回 id/vcpu/ram；缺 disk 时再 GET /templates/{id} 从
// createRequest.annotations["cube.master.rootfs.writable_layer_size"]（或 volume size_limit）补齐。
func (p *CubeProvider) Resolve(ctx context.Context, req provider.Request) (*provider.Result, error) {
	// Private cube.dev/template-id wins. Public/env template is only a fallback.
	privateID := annotation(req, annCubeTemplate)
	fallbackID := firstNonEmpty(annotation(req, provider.AnnTemplate), strings.TrimSpace(req.Template))
	if privateID != "" && fallbackID != "" && privateID != fallbackID {
		return nil, fmt.Errorf("cube.dev/template-id %q conflicts with sandbox.cri/template or TEMPLATE_NAME %q", privateID, fallbackID)
	}
	annotatedID := firstNonEmpty(privateID, fallbackID)
	userVCPU := annotation(req, annCubeVCPU)
	userRAM := annotation(req, annCubeRAM)
	userDisk := annotation(req, annCubeDisk)
	if userVCPU == "" {
		userVCPU = annotation(req, provider.AnnVCPU)
	}
	if userRAM == "" {
		userRAM = annotation(req, provider.AnnMemoryMB)
	}
	if userDisk == "" {
		userDisk = annotation(req, provider.AnnDiskMB)
	}
	vcpu, ram, disk := userVCPU, userRAM, userDisk
	templateID := annotatedID
	template := annotatedID
	needSpec := templateID == "" || vcpu == "" || ram == ""
	needValidate := template != "" && p.apiURL != "" && (userVCPU != "" || userRAM != "" || userDisk != "")

	if template == "" {
		annotations := provider.Unified(p.Handler(), "", "")
		annotations[annE2BTeamID] = cubeTeamID(annotation(req, annE2BTeamID), p.teamID)
		return &provider.Result{Annotations: annotations, RuntimeClass: p.Handler()}, nil
	}

	var resolved resolveResponse
	if needSpec || needValidate {
		var err error
		resolved, err = p.resolveTemplate(ctx, template)
		if err != nil {
			return nil, err
		}
		// Only fill template-id when the caller did not already set the private key.
		if privateID == "" {
			templateID = resolved.TemplateID
		}
		if vcpu == "" {
			vcpu = fmt.Sprintf("%d", resolved.VCPU)
		}
		if ram == "" {
			ram = fmt.Sprintf("%d", resolved.RAMMB)
		}
		if disk == "" && resolved.DiskMB != "" {
			disk = resolved.DiskMB
		}
	}
	if disk == "" {
		got, err := p.diskFromTemplate(ctx, firstNonEmpty(templateID, template))
		if err != nil {
			return nil, err
		}
		disk = got
	}
	if needValidate || needSpec {
		if err := matchTemplateQuantity("cube.dev/vcpu", userVCPU, fmt.Sprintf("%d", resolved.VCPU)); err != nil {
			return nil, err
		}
		if err := matchTemplateQuantity("cube.dev/ram-mb", userRAM, fmt.Sprintf("%d", resolved.RAMMB)); err != nil {
			return nil, err
		}
	}
	if userDisk != "" {
		wantDisk := disk
		if resolved.DiskMB != "" {
			wantDisk = resolved.DiskMB
		} else if p.apiURL != "" {
			got, err := p.diskFromTemplate(ctx, firstNonEmpty(templateID, template))
			if err != nil {
				return nil, err
			}
			wantDisk = got
		}
		if err := matchTemplateQuantity("cube.dev/disk-mb", userDisk, wantDisk); err != nil {
			return nil, err
		}
	}
	if err := requireCubeCreateAnnotations(req.Annotations); err != nil {
		return nil, err
	}

	annotations := provider.Unified(p.Handler(), "", templateID)
	annotations[annCubeTemplate] = templateID
	annotations[annCubeVCPU] = vcpu
	annotations[annCubeRAM] = ram
	annotations[annE2BTeamID] = cubeTeamID(annotation(req, annE2BTeamID), p.teamID)
	if disk != "" {
		annotations[annCubeDisk] = disk
	}
	return &provider.Result{Annotations: annotations, RuntimeClass: p.Handler()}, nil
}

func requireCubeCreateAnnotations(annotations map[string]string) error {
	missing := make([]string, 0, 3)
	if annotation(provider.Request{Annotations: annotations}, annCubeImage) == "" {
		missing = append(missing, annCubeImage)
	}
	hasCommand := annotation(provider.Request{Annotations: annotations}, annCubeCommand) != ""
	hasArgs := annotation(provider.Request{Annotations: annotations}, annCubeArgs) != ""
	if !hasCommand && !hasArgs {
		missing = append(missing, annCubeCommand+"|"+annCubeArgs)
	}
	hasRootfs := false
	for key := range annotations {
		if strings.HasPrefix(key, "cube.master.rootfs.") {
			hasRootfs = true
			break
		}
	}
	if !hasRootfs {
		missing = append(missing, "cube.master.rootfs.*")
	}
	if len(missing) == 0 {
		return nil
	}
	return fmt.Errorf("cube create annotations incomplete; fill appendix C keys: %s", strings.Join(missing, ", "))
}

func matchTemplateQuantity(key, got, want string) error {
	got = strings.TrimSpace(got)
	want = strings.TrimSpace(want)
	if got == "" || want == "" {
		return nil
	}
	if equalMemoryQuantity(got, want) {
		return nil
	}
	return fmt.Errorf("%s %q must equal the template value %q", key, got, want)
}

func equalMemoryQuantity(a, b string) bool {
	if a == b {
		return true
	}
	na, okA := normalizeQuantity(a)
	nb, okB := normalizeQuantity(b)
	return okA && okB && na == nb
}

func normalizeQuantity(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", false
	}
	if _, err := strconv.Atoi(raw); err == nil {
		return raw + "Mi", true
	}
	return raw, true
}

type resolveResponse struct {
	TemplateID string `json:"template_id"`
	VCPU       int32  `json:"vcpu"`
	RAMMB      int32  `json:"ram_mb"`
	// DiskMB 可选：现行 CubeAPI resolve 不返回；若后续补齐则直接用，免二次 GET。
	DiskMB string `json:"disk_mb,omitempty"`
}

func (p *CubeProvider) resolveTemplate(ctx context.Context, template string) (resolveResponse, error) {
	if p.apiURL == "" {
		return resolveResponse{}, fmt.Errorf("cube template %q is missing vcpu/ram and CUBE_API_URL is unset", template)
	}
	body, err := json.Marshal(map[string]string{"template": template})
	if err != nil {
		return resolveResponse{}, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.apiURL+"/templates/resolve", bytes.NewReader(body))
	if err != nil {
		return resolveResponse{}, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	resp, err := p.client.Do(httpReq)
	if err != nil {
		return resolveResponse{}, err
	}
	defer resp.Body.Close()
	payload, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return resolveResponse{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return resolveResponse{}, fmt.Errorf("cube resolve %s: %s", resp.Status, strings.TrimSpace(string(payload)))
	}
	var out resolveResponse
	if err := json.Unmarshal(payload, &out); err != nil {
		return resolveResponse{}, err
	}
	if out.DiskMB == "" {
		var raw map[string]json.RawMessage
		if json.Unmarshal(payload, &raw) == nil {
			if b, ok := raw["disk_mb"]; ok {
				out.DiskMB = normalizeDiskQuantity(b)
			}
		}
	}
	if out.TemplateID == "" || out.VCPU <= 0 || out.RAMMB <= 0 {
		return resolveResponse{}, fmt.Errorf("cube resolve returned an incomplete spec")
	}
	return out, nil
}

func (p *CubeProvider) diskFromTemplate(ctx context.Context, templateID string) (string, error) {
	if p.apiURL == "" {
		return "", fmt.Errorf("cube template %q is missing disk-mb and CUBE_API_URL is unset", templateID)
	}
	templateID = strings.TrimSpace(templateID)
	if templateID == "" {
		return "", fmt.Errorf("cube template id is required to resolve disk-mb")
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, p.apiURL+"/templates/"+templateID, nil)
	if err != nil {
		return "", err
	}
	resp, err := p.client.Do(httpReq)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	payload, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("cube get template %s: %s", resp.Status, strings.TrimSpace(string(payload)))
	}
	disk, err := diskFromTemplatePayload(payload)
	if err != nil {
		return "", fmt.Errorf("cube template %q: %w", templateID, err)
	}
	return disk, nil
}

func diskFromTemplatePayload(payload []byte) (string, error) {
	var root map[string]json.RawMessage
	if err := json.Unmarshal(payload, &root); err != nil {
		return "", err
	}
	crRaw, ok := root["createRequest"]
	if !ok {
		crRaw, ok = root["create_request"]
	}
	if !ok {
		return "", fmt.Errorf("createRequest missing; cannot derive disk-mb")
	}
	var cr map[string]json.RawMessage
	if err := json.Unmarshal(crRaw, &cr); err != nil {
		return "", err
	}
	if annRaw, ok := cr["annotations"]; ok {
		var anns map[string]string
		if json.Unmarshal(annRaw, &anns) == nil {
			if v := strings.TrimSpace(anns["cube.master.rootfs.writable_layer_size"]); v != "" {
				return v, nil
			}
		}
	}
	if volRaw, ok := cr["volumes"]; ok {
		var volumes []map[string]json.RawMessage
		if json.Unmarshal(volRaw, &volumes) == nil {
			for _, vol := range volumes {
				if disk := sizeLimitFromVolume(vol); disk != "" {
					return disk, nil
				}
			}
		}
	}
	return "", fmt.Errorf("no writable_layer_size or volume size_limit for disk-mb")
}

func sizeLimitFromVolume(vol map[string]json.RawMessage) string {
	for _, key := range []string{"volume_source", "volumeSource"} {
		srcRaw, ok := vol[key]
		if !ok {
			continue
		}
		var src map[string]json.RawMessage
		if json.Unmarshal(srcRaw, &src) != nil {
			continue
		}
		for _, edKey := range []string{"empty_dir", "emptyDir"} {
			edRaw, ok := src[edKey]
			if !ok {
				continue
			}
			var ed map[string]json.RawMessage
			if json.Unmarshal(edRaw, &ed) != nil {
				continue
			}
			for _, limKey := range []string{"size_limit", "sizeLimit"} {
				if limRaw, ok := ed[limKey]; ok {
					if v := normalizeDiskQuantity(limRaw); v != "" {
						return v
					}
				}
			}
		}
	}
	return ""
}

func normalizeDiskQuantity(raw json.RawMessage) string {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return ""
	}
	if strings.HasPrefix(s, "\"") {
		var str string
		if json.Unmarshal(raw, &str) == nil {
			return strings.TrimSpace(str)
		}
	}
	var num json.Number
	if json.Unmarshal(raw, &num) == nil {
		return num.String()
	}
	return strings.Trim(s, `"`)
}

// cubeTeamID picks the team written onto e2b.dev/team-id.
// A UUID already on the request wins, then CUBE_TEAM_ID, then the nil UUID.
// Non-UUID values such as "team-1" are skipped: pause-snapshot rejects them.
func cubeTeamID(candidate, configured string) string {
	if id, ok := parseTeamUUID(candidate); ok {
		return id
	}
	if id, ok := parseTeamUUID(configured); ok {
		return id
	}
	return nilTeamID
}

func parseTeamUUID(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if len(raw) != 36 {
		return "", false
	}
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return "", false
			}
		default:
			if !isHex(c) {
				return "", false
			}
		}
	}
	return raw, true
}

func isHex(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

func annotation(req provider.Request, key string) string {
	if req.Annotations == nil {
		return ""
	}
	return strings.TrimSpace(req.Annotations[key])
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}
