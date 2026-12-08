package app

import (
	"fmt"
	"regexp"
	"strings"

	"deepapps/internal/build"
	"deepapps/internal/config"
	"deepapps/internal/docker"
	"deepapps/internal/model"
)

// 名称与标签相关的常量。
const (
	// containerPrefix 是容器名前缀，最终形态 app-<ulid-suffix>。
	containerPrefix = "app-"
	// volumePrefix 是数据卷前缀，最终形态 dta-<ulid-suffix>。
	volumePrefix = "dta-"
	// networkPrefix 是每用户网络前缀，最终形态 dt-u<uid>。
	networkPrefix = "dt-u"
	// managedLabelValue 是 deeptalk.managed 标签的值。
	managedLabelValue = "1"
)

// slugPattern 是公网 URL 片段的合法形态：小写字母数字与短横线，首字符必须是字母数字。
// 限制长度 32 是为了让 /app/<slug>/ 这类路径保持可读。
var slugPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)

// NetworkName 返回每用户网络名：dt-u<uid>。
//
// 这是**唯一**的生成入口，禁止在别处拼字符串：
// 一旦某个地方拼错（比如写成 dt-u/42），容器就会被建到不存在的网络上，
// 而这种错误在测试里很难发现，上线后表现为「应用起不来但没报错」。
func NetworkName(owner uint64) string {
	return fmt.Sprintf("%s%d", networkPrefix, owner)
}

// ContainerName 返回容器名：app-<ulid 后缀>。
// 去掉 app_ 前缀是因为 Docker 名称不允许下划线以外的怪异字符，
// 而 app_ 里的下划线虽然合法，但统一成短横线更符合命名习惯。
func ContainerName(appID string) string {
	return containerPrefix + model.ULIDSuffix(appID)
}

// VolumeName 返回数据卷名：dta-<ulid 后缀>。
func VolumeName(appID string) string {
	return volumePrefix + model.ULIDSuffix(appID)
}

// ParseOwnerNetwork 从网络名解析 owner，返回 ok=false 表示不是用户网络。
// 对账清理空网络时需要它判断「这个网络是不是我们建的」。
func ParseOwnerNetwork(name string) (uint64, bool) {
	if !strings.HasPrefix(name, networkPrefix) {
		return 0, false
	}
	var owner uint64
	if _, err := fmt.Sscanf(strings.TrimPrefix(name, networkPrefix), "%d", &owner); err != nil {
		return 0, false
	}
	return owner, true
}

// Labels 组装容器标签。
//
// 这些标签是「重启后对齐」的唯一依据（不靠内存状态），
// 因此 revision/owner/slug/name/kind/port 必须一起写全，收养时才能还原完整记录。
func Labels(a *App, revision uint32) map[string]string {
	return map[string]string{
		docker.LabelManaged:  managedLabelValue,
		docker.LabelApp:      a.ID,
		docker.LabelOwner:    fmt.Sprintf("%d", a.Owner),
		docker.LabelRevision: fmt.Sprintf("%d", revision),
		docker.LabelSlug:     a.Slug,
		docker.LabelName:     a.Name,
		docker.LabelKind:     a.Kind,
		docker.LabelPort:     fmt.Sprintf("%d", a.Port),
		docker.LabelCreated:  model.Now().UTC().Format("2006-01-02T15:04:05Z"),
	}
}

// NetworkLabels 组装用户网络标签。
func NetworkLabels(owner uint64) map[string]string {
	return map[string]string{
		docker.LabelNetworkType: "user",
		docker.LabelOwner:       fmt.Sprintf("%d", owner),
	}
}

// VolumeLabels 组装数据卷标签。
func VolumeLabels(a *App) map[string]string {
	return map[string]string{
		docker.LabelVolumeType: "app",
		docker.LabelApp:        a.ID,
		docker.LabelOwner:      fmt.Sprintf("%d", a.Owner),
	}
}

// ContainerEnv 组装容器环境变量。
//
// 只注入运行必需的三项：
//   - PORT：应用据此监听；模板里的 CMD 已经用同一个值，注入是为了让框架自己读取；
//   - TZ：日志时间戳与业务时区一致；
//   - DT_APP_ID：便于应用自查身份。
//
// 刻意不注入任何密钥或宿主机信息。
func ContainerEnv(a *App) []string {
	return []string{
		fmt.Sprintf("PORT=%d", a.Port),
		"TZ=Asia/Shanghai",
		fmt.Sprintf("DT_APP_ID=%s", a.ID),
	}
}

// NormalizeSlug 把任意字符串规范化成合法 slug。
// 用于「调用方没给 slug，从 name 派生」的场景；中文名会被清空，由调用方兜底成随机串。
func NormalizeSlug(name string) string {
	lowered := strings.ToLower(strings.TrimSpace(name))
	var b strings.Builder
	lastDash := false
	for _, r := range lowered {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
			lastDash = false
		default:
			// 其它字符（中文、空格、标点）统一折叠成单个短横线。
			if b.Len() > 0 && !lastDash {
				b.WriteByte('-')
				lastDash = true
			}
		}
	}
	slug := strings.Trim(b.String(), "-")
	if len(slug) > 32 {
		slug = strings.TrimRight(slug[:32], "-")
	}
	if slug == "" || !slugPattern.MatchString(slug) {
		return ""
	}
	return slug
}

// ValidSlug 判断 slug 是否合法。
func ValidSlug(slug string) bool { return slugPattern.MatchString(slug) }

// ValidateCreate 校验建应用入参，并把缺省值补成具体值。
//
// 这里是「不信任调用方」的第一道关卡：memory/cpu/ttl/port 全部按配置区间复核，
// 基础镜像走白名单。特权进程（Docker daemon 访问方）是最后一道防线。
func ValidateCreate(cfg *config.Config, in *CreateRequest) error {
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" {
		return fmt.Errorf("%w: name 不能为空", ErrInvalidArgument)
	}
	if len([]rune(in.Name)) > 48 {
		return fmt.Errorf("%w: name 超过 48 个字符", ErrInvalidArgument)
	}

	in.Kind = strings.ToLower(strings.TrimSpace(in.Kind))
	if !build.ValidKind(in.Kind) {
		return fmt.Errorf("%w: kind 只能是 %s", ErrInvalidArgument, strings.Join(build.Kinds(), " / "))
	}

	if err := build.ValidateBaseImage(in.Kind, in.BaseImage); err != nil {
		return fmt.Errorf("%w: %v", ErrBaseImageDenied, err)
	}

	// 缺省值来自配置，而不是硬编码在控制器里。
	if in.MemoryMB == 0 {
		in.MemoryMB = cfg.Runtime.MemoryMBDefault
	}
	if in.MemoryMB < cfg.Runtime.MemoryMBMin || in.MemoryMB > cfg.Runtime.MemoryMBMax {
		return fmt.Errorf("%w: memory_mb 必须在 %d~%d 之间",
			ErrInvalidArgument, cfg.Runtime.MemoryMBMin, cfg.Runtime.MemoryMBMax)
	}

	if in.CPU == 0 {
		in.CPU = cfg.Runtime.CPUDefault
	}
	if in.CPU < cfg.Runtime.CPUMin || in.CPU > cfg.Runtime.CPUMax {
		return fmt.Errorf("%w: cpu 必须在 %.2f~%.2f 之间",
			ErrInvalidArgument, cfg.Runtime.CPUMin, cfg.Runtime.CPUMax)
	}

	if in.Port == 0 {
		in.Port = cfg.Runtime.PortDefault
	}
	if in.Port < cfg.Runtime.PortMin || in.Port > 65535 {
		return fmt.Errorf("%w: port 必须在 %d~65535 之间（非 root 不能绑定低位端口）",
			ErrInvalidArgument, cfg.Runtime.PortMin)
	}

	if in.TTLSeconds == 0 {
		in.TTLSeconds = cfg.Runtime.TTLSecondsDefault
	}
	// ttl_seconds 允许显式传 0 表示「永不过期」，但 JSON 的 0 与「未传」无法区分，
	// 因此约定：未传用默认值，显式永不过期需要传 -1（内部转换成 0）。
	if in.TTLSeconds == -1 {
		in.TTLSeconds = 0
	} else if in.TTLSeconds < 60 || in.TTLSeconds > cfg.Runtime.TTLSecondsMax {
		return fmt.Errorf("%w: ttl_seconds 必须在 60~%d 之间（-1 表示永不过期）",
			ErrInvalidArgument, cfg.Runtime.TTLSecondsMax)
	}

	if in.Slug != "" {
		in.Slug = strings.ToLower(strings.TrimSpace(in.Slug))
		if !ValidSlug(in.Slug) {
			return fmt.Errorf("%w: slug 只允许小写字母、数字与短横线，且不超过 32 个字符", ErrInvalidArgument)
		}
	}
	return nil
}

// label 键的本地别名：对账与收养代码里出现频率很高，短名字可读性更好。
const (
	dockerLabelManaged  = docker.LabelManaged
	dockerLabelApp      = docker.LabelApp
	dockerLabelOwner    = docker.LabelOwner
	dockerLabelRevision = docker.LabelRevision
	dockerLabelSlug     = docker.LabelSlug
	dockerLabelName     = docker.LabelName
	dockerLabelKind     = docker.LabelKind
	dockerLabelPort     = docker.LabelPort
)
