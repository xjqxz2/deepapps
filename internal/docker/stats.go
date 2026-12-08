package docker

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/pkg/stdcopy"
)

// 日志读取的硬上限：先读这么多，再从尾部截到 logTailMaxBytes。
// 容器日志可能是几百 MB，全量读进内存会直接 OOM。
const (
	maxLogReadBytes = 1 << 20   // 1MB
	logTailMaxBytes = 256 << 10 // 256KB
	// statsSampleGap 是两次采样的间隔：CPU% 需要「时间差 × 用量差」才能算，
	// 单次 one-shot 采样的 precpu 在容器刚启动时经常是零，算出来会变成 0% 或爆表。
	statsSampleGap = 120 * time.Millisecond
)

// ContainerStats 采样一次资源占用。
//
// CPU 百分比口径：相对**单核**（100 = 占满 1 核），公式
//
//	cpu% = (Δcontainer_usage / Δsystem_usage) × online_cpus × 100
//
// 这里取两次采样做差，不依赖 daemon 是否填了 precpu。
func (e *Engine) ContainerStats(ctx context.Context, name string) (*Stats, error) {
	first, err := e.statsOnce(ctx, name)
	if err != nil {
		return nil, err
	}

	// 间隔等待要能被 ctx 取消，避免请求超时后还卡在这里。
	timer := time.NewTimer(statsSampleGap)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		// 拿不到第二次采样就退化为「内存/网络用量可用，CPU 未知」。
		return convertStats(first, nil), nil
	case <-timer.C:
	}

	second, err := e.statsOnce(ctx, name)
	if err != nil {
		return convertStats(first, nil), nil
	}
	return convertStats(second, first), nil
}

// statsOnce 取一次原始 stats。
func (e *Engine) statsOnce(ctx context.Context, name string) (*container.StatsResponse, error) {
	resp, err := e.cli.ContainerStatsOneShot(ctx, name)
	if err != nil {
		// 容器未运行时 daemon 返回 409；归一成 ErrNotRunning 让上层能区分
		// 「没跑」和「daemon 挂了」。
		if IsConflict(normalize(err)) {
			return nil, ErrNotRunning
		}
		return nil, normalize(err)
	}
	defer func() { _ = resp.Body.Close() }()

	var out container.StatsResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("解析 stats: %w", err)
	}
	return &out, nil
}

// convertStats 把 SDK 的原始结构换算成领域 Stats。
// prev 为 nil 时 CPU 百分比记为 0（无法算差值）。
func convertStats(cur, prev *container.StatsResponse) *Stats {
	out := &Stats{SampledAt: time.Now().UTC()}
	if cur == nil {
		return out
	}

	// 内存：Docker CLI 的口径是 usage 减去 inactive_file（page cache），
	// 不减的话「进程只占 3MB」会显示成几十 MB。
	mem := cur.MemoryStats
	usage := mem.Usage
	if inactive, ok := mem.Stats["inactive_file"]; ok && inactive < usage {
		usage -= inactive
	}
	out.MemoryBytes = usage
	out.MemoryLimitBytes = mem.Limit

	// 网络：把所有网卡的收发加总；闲置判定看的就是这个数的增量。
	for _, n := range cur.Networks {
		out.NetRxBytes += n.RxBytes
		out.NetTxBytes += n.TxBytes
	}

	out.PIDs = cur.PidsStats.Current

	if prev != nil && cur.Read.After(prev.Read) {
		cpuDelta := float64(cur.CPUStats.CPUUsage.TotalUsage) - float64(prev.CPUStats.CPUUsage.TotalUsage)
		sysDelta := float64(cur.CPUStats.SystemUsage) - float64(prev.CPUStats.SystemUsage)
		online := float64(cur.CPUStats.OnlineCPUs)
		if online == 0 {
			online = float64(len(cur.CPUStats.CPUUsage.PercpuUsage))
		}
		if sysDelta > 0 && cpuDelta >= 0 && online > 0 {
			out.CPUPercent = cpuDelta / sysDelta * online * 100
			// 保留一位小数即可，浮点抖动没有意义。
			out.CPUPercent = float64(int64(out.CPUPercent*10+0.5)) / 10
		}
	}
	return out
}

// ContainerLogs 读取容器日志尾部（stdout + stderr，按时间合并）。
//
// docker logs 默认返回多路复用流（stdout/stderr 交错），必须用 stdcopy 解复用，
// 否则输出里会夹着二进制头。我们的容器都是 TTY=false，所以这条路径恒定成立。
func (e *Engine) ContainerLogs(ctx context.Context, name string, tail int) (*LogResult, error) {
	if tail <= 0 {
		tail = 200
	}
	rc, err := e.cli.ContainerLogs(ctx, name, container.LogsOptions{
		ShowStdout: true,
		ShowStderr: true,
		Tail:       strconv.Itoa(tail),
		Follow:     false, // 不支持 follow：长连接会让 Shutdown 卡住
	})
	if err != nil {
		return nil, normalize(err)
	}
	defer func() { _ = rc.Close() }()

	var buf bytes.Buffer
	if _, err := stdcopy.StdCopy(&buf, &buf, io.LimitReader(rc, maxLogReadBytes)); err != nil {
		// 解复用失败通常是流被截断（容器刚好退出），把已读到的内容返回，
		// 让调用方至少能看到半截日志，而不是完全失败。
		if buf.Len() == 0 {
			return nil, fmt.Errorf("解复用容器日志: %w", err)
		}
	}

	text := buf.String()
	result := &LogResult{}
	if len(text) > logTailMaxBytes {
		text = text[len(text)-logTailMaxBytes:]
		result.Truncated = true
	}
	result.Log = text
	result.Bytes = len(text)
	return result, nil
}
