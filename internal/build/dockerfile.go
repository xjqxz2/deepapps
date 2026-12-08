package build

import (
	"fmt"
	"strings"
)

// 应用形态（kind）。它决定 Dockerfile 模板，也就决定了基础镜像。
const (
	KindStatic = "static" // 纯静态文件：alpine + busybox httpd
	KindNode   = "node"   // Node.js：node:22-alpine
	KindPython = "python" // Python：python:3.12-alpine
	KindGo     = "go"     // Go：golang:1.26-alpine 构建 + alpine 运行
)

// 基础镜像常量。写死在这里，**不从调用方透传**：
// 白名单唯一的落地方式就是「deepapps 自己生成 Dockerfile」，调用方根本没有机会写 FROM。
const (
	ImageAlpine = "alpine:3.20"
	ImageNode   = "node:22-alpine"
	ImagePython = "python:3.12-alpine"
	ImageGolang = "golang:1.26-alpine"
	// ImageDebian 是 debian 族的保留项：仅当某个 kind 确实需要 glibc 时才会被启用。
	// v1 的四个 kind 都能用 alpine 满足，因此它**不会**被 GenerateDockerfile 选中，
	// 显式传入时按 base_image_denied 处理（白名单 = 可发射集合，避免「白名单里有但用不了」的歧义）。
	ImageDebian = "debian:12-slim"
)

// baseImageByKind 是 kind → 运行镜像的映射。
// 注意：go 的**运行**镜像是 alpine，golang 只用于构建阶段。
var baseImageByKind = map[string]string{
	KindStatic: ImageAlpine,
	KindNode:   ImageNode,
	KindPython: ImagePython,
	KindGo:     ImageAlpine,
}

// whitelist 是允许出现在 Dockerfile 里的全部镜像。
// 只允许 alpine / debian 两族与其官方语言变体；`FROM ubuntu` 之类一律拒绝
// （防 apt 把磁盘撑满，也防拿镜像当通用执行环境）。
var whitelist = map[string]bool{
	ImageAlpine: true,
	ImageNode:   true,
	ImagePython: true,
	ImageGolang: true,
	ImageDebian: true,
}

// Kinds 返回全部合法 kind，用于错误提示与校验。
func Kinds() []string { return []string{KindStatic, KindNode, KindPython, KindGo} }

// ValidKind 判断 kind 是否合法。
func ValidKind(kind string) bool {
	_, ok := baseImageByKind[kind]
	return ok
}

// Whitelisted 判断镜像是否在白名单内（大小写敏感：Docker 镜像名必须小写）。
func Whitelisted(image string) bool { return whitelist[image] }

// BaseImageFor 返回某 kind 的运行镜像。
func BaseImageFor(kind string) (string, error) {
	image, ok := baseImageByKind[kind]
	if !ok {
		return "", fmt.Errorf("未知的应用形态 %q（可选：%s）", kind, strings.Join(Kinds(), " / "))
	}
	return image, nil
}

// ValidateBaseImage 校验调用方显式传入的基础镜像。
//
// 三条规则：
//  1. 必须在白名单内；
//  2. 必须属于该 kind 可用的镜像集合（避免用 node 镜像跑 static 这种错配）；
//  3. 空值表示「用 kind 默认」，直接通过。
func ValidateBaseImage(kind, requested string) error {
	if strings.TrimSpace(requested) == "" {
		return nil
	}
	if !Whitelisted(requested) {
		return fmt.Errorf("基础镜像 %q 不在白名单内（允许：%s）", requested, strings.Join(allowedImages(), ", "))
	}
	switch kind {
	case KindStatic:
		// 静态应用只允许纯 alpine：不引 nginx，保持单一运行路径。
		if requested == ImageAlpine {
			return nil
		}
	case KindNode:
		if requested == ImageNode {
			return nil
		}
	case KindPython:
		if requested == ImagePython {
			return nil
		}
	case KindGo:
		// go 的运行镜像必须是 alpine；golang 只作为构建阶段的镜像出现。
		if requested == ImageAlpine {
			return nil
		}
	default:
		return fmt.Errorf("未知的应用形态 %q", kind)
	}
	return fmt.Errorf("基础镜像 %q 与形态 %q 不匹配", requested, kind)
}

// allowedImages 返回白名单镜像列表（排序稳定，便于错误提示与单测）。
func allowedImages() []string {
	return []string{ImageAlpine, ImageDebian, ImageGolang, ImageNode, ImagePython}
}

// RequiredFiles 返回该 kind 必须存在的源码文件（任意一个存在即可）。
// 在上传阶段就校验，避免「传完源码、开始构建才发现少了 package.json」。
func RequiredFiles(kind string) []string {
	switch kind {
	case KindStatic:
		return []string{"index.html"}
	case KindNode:
		return []string{"package.json"}
	case KindPython:
		return []string{"requirements.txt", "app.py"}
	case KindGo:
		return []string{"go.mod"}
	default:
		return nil
	}
}

// 运行期用户 UID。容器不以 root 运行是硬要求：
//   - alpine/python 用 65532（nobody 风格的高位 UID，避免与镜像内既有用户冲突）；
//   - node 官方镜像自带 node 用户 uid=1000，直接用它的 home 权限最省事。
const (
	runUIDAlpine = "65532:65532" // alpine / python 运行用户
	runUIDNode   = "1000:1000"   // node 镜像自带的 node 用户
)

// DockerfileOptions 是生成模板所需的参数。
type DockerfileOptions struct {
	Kind    string // 应用形态
	Port    int    // 容器内监听端口
	GoProxy string // go 构建期的模块代理，空则用默认
}

// GenerateDockerfile 按 kind 生成 Dockerfile。
//
// 关键决策（见 SPEC 6.2）：
//   - 静态应用用 alpine + busybox httpd，**不用 nginx**：镜像 ~8MB、构建 1–3 秒，
//     而且只有一条运行路径；SPA 约定 hash 路由，不需要任何 rewrite 规则。
//   - 所有模板都 USER 非 root、都监听 PORT 环境变量、都把 /data 交给运行用户。
//   - 模板里 COPY 用 `package*.json` / `go.*` 这种静态前缀通配，
//     避免 package-lock.json / go.sum 缺失时 COPY 直接报错。
func GenerateDockerfile(opt DockerfileOptions) (string, error) {
	if opt.Port <= 0 {
		return "", fmt.Errorf("端口必须为正数")
	}
	port := fmt.Sprintf("%d", opt.Port)

	switch opt.Kind {
	case KindStatic:
		// Alpine 的 busybox 默认**没有编译 httpd applet**，httpd 被拆到了 busybox-extras 包里
		// （/usr/sbin/httpd 是指向 busybox-extras 的软链）。所以这里显式装它——
		// 走的仍然是 busybox 的 httpd，不是 nginx，运行路径依旧只有一条。
		// `-f` 表示前台运行，否则容器启完立刻退出。
		return strings.Join([]string{
			"# 由 deepapps 生成；不接受用户提供的 Dockerfile",
			"FROM " + ImageAlpine,
			"RUN apk add --no-cache busybox-extras \\",
			" && mkdir -p /app /data && chown -R " + runUIDAlpine + " /data",
			"WORKDIR /app",
			"COPY . /app",
			"USER " + runUIDAlpine,
			"EXPOSE " + port,
			`CMD ["httpd","-f","-p","` + port + `","-h","/app"]`,
			"",
		}, "\n"), nil

	case KindNode:
		return strings.Join([]string{
			"# 由 deepapps 生成；不接受用户提供的 Dockerfile",
			"FROM " + ImageNode,
			"WORKDIR /app",
			"COPY package*.json ./",
			"RUN npm ci --omit=dev --no-audit --no-fund || npm install --omit=dev --no-audit --no-fund",
			"COPY . /app",
			"RUN mkdir -p /data && chown -R " + runUIDNode + " /data",
			"USER " + runUIDNode,
			"ENV NODE_ENV=production PORT=" + port,
			"EXPOSE " + port,
			`CMD ["npm","start"]`,
			"",
		}, "\n"), nil

	case KindPython:
		return strings.Join([]string{
			"# 由 deepapps 生成；不接受用户提供的 Dockerfile",
			"FROM " + ImagePython,
			"WORKDIR /app",
			"COPY requirements.txt ./",
			"RUN pip install --no-cache-dir -r requirements.txt",
			"COPY . /app",
			"RUN mkdir -p /data && chown -R " + runUIDAlpine + " /data",
			"USER " + runUIDAlpine,
			"ENV PYTHONUNBUFFERED=1 PORT=" + port,
			"EXPOSE " + port,
			`CMD ["python","app.py"]`,
			"",
		}, "\n"), nil

	case KindGo:
		proxy := opt.GoProxy
		if proxy == "" {
			proxy = "https://goproxy.cn,direct"
		}
		return strings.Join([]string{
			"# 由 deepapps 生成；不接受用户提供的 Dockerfile",
			"FROM " + ImageGolang + " AS build",
			"WORKDIR /src",
			"ENV GOFLAGS=-mod=mod",
			"ENV GOPROXY=" + proxy,
			"COPY go.* ./",
			"RUN go mod download",
			"COPY . .",
			"RUN CGO_ENABLED=0 go build -trimpath -ldflags=\"-s -w\" -o /out/app .",
			"FROM " + ImageAlpine,
			"WORKDIR /app",
			"COPY --from=build /out/app /usr/local/bin/app",
			"RUN mkdir -p /data && chown " + runUIDAlpine + " /data",
			"USER " + runUIDAlpine,
			"ENV PORT=" + port,
			"EXPOSE " + port,
			`CMD ["/usr/local/bin/app"]`,
			"",
		}, "\n"), nil

	default:
		return "", fmt.Errorf("未知的应用形态 %q", opt.Kind)
	}
}

// ImageTag 返回某版本的镜像名：deepapps/<app_id>:r<N>。
// 镜像名必须小写，而 app_id 本身就是小写 ULID，可以直接拼。
func ImageTag(appID string, revision uint32) string {
	return fmt.Sprintf("deepapps/%s:r%d", appID, revision)
}
