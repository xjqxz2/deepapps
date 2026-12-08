package docker

// 容器标签键。
//
// 前四个是需求点名的：deeptalk.app / deeptalk.owner / deeptalk.revision 用于重启后对齐，
// 而 deeptalk.managed 是**唯一开关**——没有这个标签的容器 deepapps 一律不碰，
// 这样宿主机上的其它容器（deeptalk、vaultwarden…）永远不会被误伤。
//
// 其余标签是为了让「收养」能把业务字段还原完整：M1 验收要求手工起的容器
// 在对账后能出现在库里，只有 app_id 是还原不出 name/slug/kind/port 的。
const (
	// LabelManaged 标记「由 deepapps 管理」，值为 "1"。
	LabelManaged = "deeptalk.managed"
	// LabelApp 记录 app_id。
	LabelApp = "deeptalk.app"
	// LabelOwner 记录属主用户 ID。
	LabelOwner = "deeptalk.owner"
	// LabelRevision 记录容器所用的 revision 号。
	LabelRevision = "deeptalk.revision"
	// LabelSlug 记录 URL 片段，收养时恢复业务字段。
	LabelSlug = "deeptalk.slug"
	// LabelName 记录展示名，收养时恢复业务字段。
	LabelName = "deeptalk.name"
	// LabelKind 记录应用形态，收养时恢复 Dockerfile 模板选择。
	LabelKind = "deeptalk.kind"
	// LabelPort 记录容器内端口，收养时恢复端口。
	LabelPort = "deeptalk.port"
	// LabelCreated 记录创建时刻（RFC3339），仅用于排障。
	LabelCreated = "deeptalk.created"

	// LabelNetworkType 标记网络类型（用户网络）。
	LabelNetworkType = "deeptalk.network"
	// LabelVolumeType 标记数据卷类型。
	LabelVolumeType = "deeptalk.volume"
)
