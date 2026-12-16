package ptadapter

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

const (
	CurrentFormatVersion = 1
	MaxScriptBytes       = 512 * 1024
	MaxPreviewItems      = 20
)

var (
	ValidAdapterIDRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
	ValidFieldKeyRE  = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_-]{0,63}$`)
	ValidOperations  = []string{"latest", "search", "rss", "download", "profile", "messages"}
	PreviewOps       = []string{"latest", "search", "rss", "profile"}
)

type SettingField struct {
	Key         string `json:"key"`
	Label       string `json:"label"`
	Type        string `json:"type,omitempty"`
	Secret      bool   `json:"secret,omitempty"`
	Required    bool   `json:"required,omitempty"`
	Placeholder string `json:"placeholder,omitempty"`
	Default     string `json:"default,omitempty"`
	Help        string `json:"help,omitempty"`
}

// AdapterPackage 表示 .hexgate-site.json v1 自定义 PT 站点脚本适配包。
type AdapterPackage struct {
	FormatVersion     int            `json:"format_version"`
	ID                string         `json:"id"`
	Name              string         `json:"name"`
	Version           string         `json:"version"`
	Description       string         `json:"description,omitempty"`
	Domains           []string       `json:"domains"`
	NetworkDomains    []string       `json:"network_domains,omitempty"`
	CredentialDomains []string       `json:"credential_domains,omitempty"`
	Operations        []string       `json:"operations"`
	SettingsFields    []SettingField `json:"settings_fields,omitempty"`
	Script            string         `json:"script"`
}

// AdapterCredentials 仅由宿主注入，严禁出现在导出包或脚本日志中。
type AdapterCredentials struct {
	Cookie        string            `json:"cookie,omitempty"`
	Authorization string            `json:"authorization,omitempty"`
	APIKey        string            `json:"api_key,omitempty"`
	Passkey       string            `json:"passkey,omitempty"`
	RSSURL        string            `json:"rss_url,omitempty"`
	UserAgent     string            `json:"user_agent,omitempty"`
	Settings      map[string]string `json:"settings,omitempty"`
}

// ExecutionInput 表示单次动作入参。
type ExecutionInput struct {
	Query       string `json:"query,omitempty"`
	IMDbID      string `json:"imdb_id,omitempty"`
	TMDBID      int    `json:"tmdb_id,omitempty"`
	MediaType   string `json:"media_type,omitempty"`
	Page        int    `json:"page,omitempty"`
	MaxPages    int    `json:"max_pages,omitempty"`
	Limit       int    `json:"limit,omitempty"`
	TorrentID   string `json:"torrent_id,omitempty"`
	DownloadURL string `json:"download_url,omitempty"`
}

// AdapterItem 表示脚本返回的标准种子条目。
type AdapterItem struct {
	TorrentID   string  `json:"torrent_id"`
	Title       string  `json:"title"`
	Subtitle    string  `json:"subtitle,omitempty"`
	PageURL     string  `json:"page_url,omitempty"`
	DownloadURL string  `json:"download_url,omitempty"`
	SizeBytes   int64   `json:"size_bytes,omitempty"`
	Seeders     int     `json:"seeders,omitempty"`
	Leechers    int     `json:"leechers,omitempty"`
	PublishTime string  `json:"publish_time,omitempty"`
	IMDbID      string  `json:"imdb_id,omitempty"`
	Free        bool    `json:"free,omitempty"`
	FreeFactor  float64 `json:"free_factor,omitempty"`
	HR          bool    `json:"hr,omitempty"`
	Category    string  `json:"category,omitempty"`
}

// AdapterProfile 表示站点资料返回结构。
type AdapterProfile struct {
	Username        string  `json:"username,omitempty"`
	UserLevel       string  `json:"user_level,omitempty"`
	UploadedBytes   int64   `json:"uploaded_bytes,omitempty"`
	DownloadedBytes int64   `json:"downloaded_bytes,omitempty"`
	Ratio           float64 `json:"ratio,omitempty"`
	Bonus           float64 `json:"bonus,omitempty"`
	UnreadMessages  int     `json:"unread_messages,omitempty"`
}

// AdapterDownloadResult 表示 download(ctx) 的标准化返回值。
type AdapterDownloadResult struct {
	TorrentBase64 string `json:"torrent_base64,omitempty"`
	DownloadURL   string `json:"download_url,omitempty"`
	FileName      string `json:"file_name,omitempty"`
}

// NormalizeDomain 将输入域名规范为小写主机名（可接受完整 URL 或纯域名）。
func NormalizeDomain(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", errors.New("域名不能为空")
	}
	if strings.Contains(s, "://") {
		u, err := url.Parse(s)
		if err != nil || strings.TrimSpace(u.Hostname()) == "" {
			return "", fmt.Errorf("无效的域名或 URL: %q", raw)
		}
		s = u.Hostname()
	} else {
		u, err := url.Parse("https://" + s)
		if err != nil || strings.TrimSpace(u.Hostname()) == "" {
			return "", fmt.Errorf("无效的域名: %q", raw)
		}
		s = u.Hostname()
	}
	s = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(s), "."))
	if s == "" || strings.ContainsAny(s, " \t\r\n/\\@") {
		return "", fmt.Errorf("无效的域名: %q", raw)
	}
	return s, nil
}

func normalizeDomainList(list []string) ([]string, error) {
	seen := make(map[string]struct{}, len(list))
	out := make([]string, 0, len(list))
	for _, raw := range list {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		d, err := NormalizeDomain(raw)
		if err != nil {
			return nil, err
		}
		if _, ok := seen[d]; ok {
			continue
		}
		seen[d] = struct{}{}
		out = append(out, d)
	}
	return out, nil
}

// NormalizeAndValidate 规范化并严格校验自定义站点适配包。
func (p *AdapterPackage) NormalizeAndValidate() error {
	if p == nil {
		return errors.New("适配包不能为空")
	}
	if p.FormatVersion == 0 {
		p.FormatVersion = CurrentFormatVersion
	}
	if p.FormatVersion != CurrentFormatVersion {
		return fmt.Errorf("不支持的 format_version=%d（当前仅支持 %d）", p.FormatVersion, CurrentFormatVersion)
	}
	p.ID = strings.ToLower(strings.TrimSpace(p.ID))
	if !ValidAdapterIDRE.MatchString(p.ID) {
		return fmt.Errorf("无效的站点 id %q（仅允许小写字母、数字、下划线和短横线，且须以字母或数字开头）", p.ID)
	}
	p.Name = strings.TrimSpace(p.Name)
	if p.Name == "" {
		return errors.New("站点名称 name 不能为空")
	}
	p.Version = strings.TrimSpace(p.Version)
	if p.Version == "" {
		p.Version = "1.0.0"
	}
	p.Description = strings.TrimSpace(p.Description)

	var err error
	p.Domains, err = normalizeDomainList(p.Domains)
	if err != nil {
		return fmt.Errorf("domains 校验失败: %w", err)
	}
	if len(p.Domains) == 0 {
		return errors.New("domains 至少需要配置一个站点主域名")
	}
	p.NetworkDomains, err = normalizeDomainList(p.NetworkDomains)
	if err != nil {
		return fmt.Errorf("network_domains 校验失败: %w", err)
	}
	p.CredentialDomains, err = normalizeDomainList(p.CredentialDomains)
	if err != nil {
		return fmt.Errorf("credential_domains 校验失败: %w", err)
	}

	seenOps := make(map[string]struct{}, len(p.Operations))
	cleanOps := make([]string, 0, len(p.Operations))
	for _, op := range p.Operations {
		norm := strings.ToLower(strings.TrimSpace(op))
		if norm == "" {
			continue
		}
		if !slices.Contains(ValidOperations, norm) {
			return fmt.Errorf("不支持的操作类型 %q（允许: %s）", op, strings.Join(ValidOperations, ", "))
		}
		if _, ok := seenOps[norm]; ok {
			continue
		}
		seenOps[norm] = struct{}{}
		cleanOps = append(cleanOps, norm)
	}
	if len(cleanOps) == 0 {
		return errors.New("operations 至少需要声明一个支持的操作（如 latest / search / rss）")
	}
	p.Operations = cleanOps

	seenFields := make(map[string]struct{}, len(p.SettingsFields))
	for i := range p.SettingsFields {
		f := &p.SettingsFields[i]
		f.Key = strings.TrimSpace(f.Key)
		if !ValidFieldKeyRE.MatchString(f.Key) {
			return fmt.Errorf("无效的 settings_fields key: %q", f.Key)
		}
		if _, dup := seenFields[f.Key]; dup {
			return fmt.Errorf("重复的 settings_fields key: %q", f.Key)
		}
		seenFields[f.Key] = struct{}{}
		f.Label = strings.TrimSpace(f.Label)
		if f.Label == "" {
			f.Label = f.Key
		}
		if strings.TrimSpace(f.Type) == "" {
			if f.Secret {
				f.Type = "password"
			} else {
				f.Type = "text"
			}
		}
	}

	p.Script = strings.TrimSpace(p.Script)
	if p.Script == "" {
		return errors.New("script 脚本内容不能为空")
	}
	if len(p.Script) > MaxScriptBytes {
		return fmt.Errorf("script 超过最大长度限制（%d KB）", MaxScriptBytes/1024)
	}
	return nil
}

// SupportsOperation 检查适配包是否声明支持指定操作。
func (p *AdapterPackage) SupportsOperation(op string) bool {
	if p == nil {
		return false
	}
	return slices.Contains(p.Operations, strings.ToLower(strings.TrimSpace(op)))
}

// PrimaryBaseURL 返回首个主域名对应的默认 HTTPS 根地址。
func (p *AdapterPackage) PrimaryBaseURL() string {
	if p == nil || len(p.Domains) == 0 {
		return ""
	}
	return "https://" + p.Domains[0]
}

// ParsePackageJSON 解析并校验 .hexgate-site.json 文本。
func ParsePackageJSON(raw []byte) (*AdapterPackage, error) {
	var pkg AdapterPackage
	if err := json.Unmarshal(raw, &pkg); err != nil {
		return nil, fmt.Errorf("解析适配包 JSON 失败: %w", err)
	}
	if err := pkg.NormalizeAndValidate(); err != nil {
		return nil, err
	}
	return &pkg, nil
}

// MarshalExportJSON 导出不含本机凭据与用户密钥的纯净 .hexgate-site.json。
func (p *AdapterPackage) MarshalExportJSON() ([]byte, error) {
	cp := *p
	return json.MarshalIndent(cp, "", "  ")
}
