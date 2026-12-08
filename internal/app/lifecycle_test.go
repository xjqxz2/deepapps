package app

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"deepapps/internal/build"
	"deepapps/internal/config"
	"deepapps/internal/docker"
	"deepapps/internal/event"
	"deepapps/internal/testutil"

	"gorm.io/gorm"
)

// testStack 是一套「假引擎 + 真数据库」的测试装配。
type testStack struct {
	apps   *Service
	builds *build.Service
	engine *docker.Fake
	cfg    *config.Config
	db     *gorm.DB
}

// newStack 构造测试装配：健康探测恒真，避免连 172.28.x 超时。
func newStack(t *testing.T) *testStack {
	t.Helper()
	db := testutil.NewDB(t)
	cfg := testutil.NewConfig(t)
	fake := docker.NewFake()
	events := event.NewService(db, cfg, nil, nil)
	builds := build.NewService(db, cfg, fake, events, nil)
	apps := NewService(db, cfg, fake, builds, events, nil)
	apps.SetProbe(func(ctx context.Context, ip string, port int, path string) bool { return true })
	return &testStack{apps: apps, builds: builds, engine: fake, cfg: cfg, db: db}
}

// createApp 建一个 static 应用。
func (s *testStack) createApp(t *testing.T, name string) *App {
	t.Helper()
	a, err := s.apps.Create(context.Background(), 42, CreateRequest{
		Name: name, Kind: build.KindStatic, TTLSeconds: 600,
	})
	if err != nil {
		t.Fatalf("创建应用失败: %v", err)
	}
	return a
}

// publishRevision 造一个「已构建完成」的版本（源码分配 + 标记 built + 镜像就位）。
func (s *testStack) publishRevision(t *testing.T, a *App) uint32 {
	t.Helper()
	b, err := s.builds.AllocateRevision(context.Background(), a.ID, 128)
	if err != nil {
		t.Fatalf("分配版本失败: %v", err)
	}
	// 真实链路由 SaveSource 建目录，这里补上，测试才能断言「裁剪是否删了源码目录」。
	dir := s.cfg.SourceDir(a.ID, b.Revision)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("创建源码目录失败: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte("<html>ok</html>"), 0o644); err != nil {
		t.Fatalf("写源码文件失败: %v", err)
	}
	if err := s.builds.MarkBuilt(context.Background(), a.ID, b.Revision); err != nil {
		t.Fatalf("标记版本失败: %v", err)
	}
	s.engine.Images[build.ImageTag(a.ID, b.Revision)] = 8 << 20
	return b.Revision
}

// deployRevision 走一遍部署流水线（等价于 build worker 成功后的回调）。
func (s *testStack) deployRevision(t *testing.T, a *App, revision uint32) {
	t.Helper()
	job := build.Job{
		AppID: a.ID, Owner: a.Owner, Revision: revision,
		BuildID: "bld_test", Kind: a.Kind, Port: a.Port,
	}
	if err := s.apps.DeployBuilt(context.Background(), job); err != nil {
		t.Fatalf("部署失败: %v", err)
	}
}

// TestLifecycleCreateDeployStopStart 覆盖「创建 → 部署 → 停止 → 再启动」。
func TestLifecycleCreateDeployStopStart(t *testing.T) {
	s := newStack(t)
	ctx := context.Background()
	a := s.createApp(t, "生命周期")

	if a.Status != StatusStopped {
		t.Fatalf("新建应用状态=%q，期望 stopped", a.Status)
	}
	if a.ContainerName == "" || a.ContainerName[:4] != "app-" {
		t.Fatalf("容器名不合预期: %q", a.ContainerName)
	}

	rev := s.publishRevision(t, a)
	s.deployRevision(t, a, rev)

	got, err := dalGetByID(ctx, s.db, a.ID)
	if err != nil {
		t.Fatalf("读应用失败: %v", err)
	}
	if got.Status != StatusRunning {
		t.Fatalf("部署后状态=%q，期望 running", got.Status)
	}
	if got.Revision != rev {
		t.Fatalf("部署后版本=%d，期望 %d", got.Revision, rev)
	}
	if got.ExpiresAt == nil {
		t.Fatal("部署后应写入 expires_at")
	}
	if got.LastAccessAt == nil {
		t.Fatal("部署后应写入 last_access_at")
	}

	// 网络与卷都该被创建。
	if _, ok := s.engine.Networks[NetworkName(42)]; !ok {
		t.Fatal("应创建每用户网络 dt-u42")
	}
	if !s.engine.Volumes[VolumeName(a.ID)] {
		t.Fatal("应创建数据卷")
	}

	// 停止：容器保留（不删），状态变 stopped。
	res, err := s.apps.Stop(ctx, 42, a.ID)
	if err != nil {
		t.Fatalf("停止失败: %v", err)
	}
	if res.App.Status != StatusStopped {
		t.Fatalf("停止后状态=%q", res.App.Status)
	}
	if _, ok := s.engine.Containers[a.ContainerName]; !ok {
		t.Fatal("stop 应保留容器（日志可查、恢复秒级）")
	}
	if s.engine.Containers[a.ContainerName].State != "exited" {
		t.Fatalf("容器状态=%q，期望 exited", s.engine.Containers[a.ContainerName].State)
	}

	// 再启动：复用已有容器，直接 start。
	res, err = s.apps.Start(ctx, 42, a.ID)
	if err != nil {
		t.Fatalf("启动失败: %v", err)
	}
	if res.App.Status != StatusRunning {
		t.Fatalf("启动后状态=%q", res.App.Status)
	}
	if s.engine.CallCount("CreateContainer") != 1 {
		t.Fatalf("复用容器不应重新创建，CreateContainer 调用次数=%d", s.engine.CallCount("CreateContainer"))
	}

	// 幂等：running 状态再 start 不应重启。
	before := s.engine.CallCount("StartContainer")
	if _, err := s.apps.Start(ctx, 42, a.ID); err != nil {
		t.Fatalf("重复启动应成功: %v", err)
	}
	if s.engine.CallCount("StartContainer") != before {
		t.Fatal("已运行的应用重复 start 不应再次启动容器")
	}
}

// TestLifecycleRollback 覆盖回滚：切到旧版本、旧版本变 running、原版本变 superseded。
func TestLifecycleRollback(t *testing.T) {
	s := newStack(t)
	ctx := context.Background()
	a := s.createApp(t, "回滚测试")

	rev1 := s.publishRevision(t, a)
	s.deployRevision(t, a, rev1)

	rev2 := s.publishRevision(t, a)
	s.deployRevision(t, a, rev2)

	res, err := s.apps.Rollback(ctx, 42, a.ID, rev1)
	if err != nil {
		t.Fatalf("回滚失败: %v", err)
	}
	if res.App.Revision != rev1 {
		t.Fatalf("回滚后版本=%d，期望 %d", res.App.Revision, rev1)
	}
	if res.PreviousRev != rev2 {
		t.Fatalf("previous_revision=%d，期望 %d", res.PreviousRev, rev2)
	}
	if !res.Rollback {
		t.Fatal("结果应标记 rollback=true")
	}

	b1, err := s.builds.ByRevision(ctx, a.ID, rev1)
	if err != nil {
		t.Fatalf("读版本 1 失败: %v", err)
	}
	if b1.Status != build.RevisionRunning {
		t.Fatalf("回滚目标版本状态=%q，期望 running", b1.Status)
	}
	b2, err := s.builds.ByRevision(ctx, a.ID, rev2)
	if err != nil {
		t.Fatalf("读版本 2 失败: %v", err)
	}
	if b2.Status != build.RevisionSuperseded {
		t.Fatalf("被替换版本状态=%q，期望 superseded", b2.Status)
	}
}

// TestRollbackImageGone 覆盖「镜像已被裁剪」：必须返回 ErrImageGone 而不是重建。
func TestRollbackImageGone(t *testing.T) {
	s := newStack(t)
	ctx := context.Background()
	a := s.createApp(t, "镜像丢了")

	rev1 := s.publishRevision(t, a)
	s.deployRevision(t, a, rev1)

	// 模拟保留策略把镜像删掉。
	delete(s.engine.Images, build.ImageTag(a.ID, rev1))

	if _, err := s.apps.Rollback(ctx, 42, a.ID, rev1); err == nil {
		t.Fatal("镜像不存在时应返回错误")
	} else if !isErr(err, ErrImageGone) {
		t.Fatalf("应返回 ErrImageGone，实际 %v", err)
	}
}

// TestRetentionAfterDeploys 覆盖保留策略：连续部署 5 次后只剩 3 个镜像（含运行中）。
func TestRetentionAfterDeploys(t *testing.T) {
	s := newStack(t)
	a := s.createApp(t, "保留测试")

	var last uint32
	for i := 0; i < 5; i++ {
		last = s.publishRevision(t, a)
		s.deployRevision(t, a, last)
	}

	keep := map[uint32]bool{}
	for i := last; i > last-3 && i > 0; i-- {
		keep[i] = true
	}
	for rev := uint32(1); rev <= last; rev++ {
		_, exists := s.engine.Images[build.ImageTag(a.ID, rev)]
		if keep[rev] && !exists {
			t.Fatalf("版本 r%d 应被保留（保留集合 %v）", rev, keep)
		}
		if !keep[rev] && exists {
			t.Fatalf("版本 r%d 应被裁剪（保留集合 %v）", rev, keep)
		}
	}

	// 源码目录同样只留 3 份。
	dirs, err := listDirs(s.cfg.SourceRoot(a.ID))
	if err != nil {
		t.Fatalf("列源码目录失败: %v", err)
	}
	if len(dirs) != 3 {
		t.Fatalf("源码目录数=%d，期望 3：%v", len(dirs), dirs)
	}

	// 运行版本必须仍然在（这是最容易写错的地方）。
	if _, ok := s.engine.Images[build.ImageTag(a.ID, last)]; !ok {
		t.Fatal("正在运行的版本镜像绝不能删")
	}
}

// TestRetentionKeepsRunningOldRevision 覆盖最容易写错的一条：
// 运行中的版本即使不在「最近 3 个」里，也绝不能被裁掉。
//
// 构造方式：先连续部署把 r1 裁掉，再手动把 r1 的镜像放回来（模拟「保留策略收紧前
// 留下的镜像」），然后回滚到 r1 —— 此时 r1 是最老版本且不在最近 3 个内，
// 裁剪必须因为「它在运行」而保留它。
func TestRetentionKeepsRunningOldRevision(t *testing.T) {
	s := newStack(t)
	ctx := context.Background()
	a := s.createApp(t, "回滚后裁剪")

	rev1 := s.publishRevision(t, a)
	s.deployRevision(t, a, rev1)
	for i := 0; i < 3; i++ {
		rev := s.publishRevision(t, a)
		s.deployRevision(t, a, rev)
	}

	// 确认 r1 已被正常裁掉。
	if _, ok := s.engine.Images[build.ImageTag(a.ID, rev1)]; ok {
		t.Fatal("前置条件：r1 应已被裁剪")
	}
	// 把 r1 的镜像放回来（模拟它仍然存在的情形），并恢复源码目录。
	s.engine.Images[build.ImageTag(a.ID, rev1)] = 8 << 20
	if err := os.MkdirAll(s.cfg.SourceDir(a.ID, rev1), 0o755); err != nil {
		t.Fatalf("恢复源码目录失败: %v", err)
	}

	if _, err := s.apps.Rollback(ctx, 42, a.ID, rev1); err != nil {
		t.Fatalf("回滚失败: %v", err)
	}

	img := build.ImageTag(a.ID, rev1)
	if _, ok := s.engine.Images[img]; !ok {
		t.Fatalf("正在运行的 r%d 镜像被裁剪删除了", rev1)
	}
	if _, err := os.Stat(s.cfg.SourceDir(a.ID, rev1)); err != nil {
		t.Fatalf("正在运行的 r%d 源码目录被删除了: %v", rev1, err)
	}
}

// TestRecycleAndDelete 覆盖回收与删除。
func TestRecycleAndDelete(t *testing.T) {
	s := newStack(t)
	ctx := context.Background()
	a := s.createApp(t, "回收删除")

	rev := s.publishRevision(t, a)
	s.deployRevision(t, a, rev)

	got, _ := dalGetByID(ctx, s.db, a.ID)
	if err := s.apps.Recycle(ctx, got, event.ReasonTTLExpired, 60); err != nil {
		t.Fatalf("回收失败: %v", err)
	}
	got, _ = dalGetByID(ctx, s.db, a.ID)
	if got.Status != StatusRecycled {
		t.Fatalf("回收后状态=%q", got.Status)
	}
	if _, ok := s.engine.Containers[a.ContainerName]; ok {
		t.Fatal("回收应删除容器")
	}
	// 镜像与源码保留（受保留策略约束，而不是回收路径删）。
	if _, ok := s.engine.Images[build.ImageTag(a.ID, rev)]; !ok {
		t.Fatal("回收不应删除镜像")
	}

	removed, err := s.apps.Delete(ctx, 42, a.ID)
	if err != nil {
		t.Fatalf("删除失败: %v", err)
	}
	if removed["images"] != 1 {
		t.Fatalf("删除镜像数=%d，期望 1", removed["images"])
	}
	if _, err := dalGetByID(ctx, s.db, a.ID); err == nil {
		t.Fatal("删除后应用记录应不存在")
	}
	if _, ok := s.engine.Images[build.ImageTag(a.ID, rev)]; ok {
		t.Fatal("删除后镜像应被清理")
	}
	if _, ok := s.engine.Volumes[VolumeName(a.ID)]; ok {
		t.Fatal("删除后数据卷应被清理")
	}
}

// TestOwnerIsolation 覆盖越权：别人的 app 一律按不存在处理。
func TestOwnerIsolation(t *testing.T) {
	s := newStack(t)
	ctx := context.Background()
	a := s.createApp(t, "隔离")

	if _, err := s.apps.Detail(ctx, 43, a.ID); err == nil {
		t.Fatal("其它 owner 不应能读到应用")
	} else if !isErr(err, ErrNotFound) {
		t.Fatalf("应返回 ErrNotFound，实际 %v", err)
	}
	if _, err := s.apps.Start(ctx, 43, a.ID); err == nil {
		t.Fatal("其它 owner 不应能操作应用")
	}
}

// TestStatusGuards 覆盖状态机守卫：构建中不能 start/stop。
func TestStatusGuards(t *testing.T) {
	s := newStack(t)
	ctx := context.Background()
	a := s.createApp(t, "状态守卫")

	if err := dalUpdate(ctx, s.db, a.ID, map[string]any{"status": StatusBuilding}); err != nil {
		t.Fatalf("写状态失败: %v", err)
	}

	if _, err := s.apps.Start(ctx, 42, a.ID); !isErr(err, ErrInvalidState) {
		t.Fatalf("building 状态下 start 应被拒，实际 %v", err)
	}
	if _, err := s.apps.Stop(ctx, 42, a.ID); !isErr(err, ErrInvalidState) {
		t.Fatalf("building 状态下 stop 应被拒，实际 %v", err)
	}
}

// TestStartWithoutRevision 覆盖「从未构建」：必须返回 image_gone 而不是 500。
func TestStartWithoutRevision(t *testing.T) {
	s := newStack(t)
	a := s.createApp(t, "没构建过")
	if _, err := s.apps.Start(context.Background(), 42, a.ID); !isErr(err, ErrImageGone) {
		t.Fatalf("应返回 ErrImageGone，实际 %v", err)
	}
}
