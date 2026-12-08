package app

import "testing"

// TestRetainSet 覆盖保留集合的核心边界：
// 「运行中」必须并入保留集合，即使它不在最近 N 个版本里。
func TestRetainSet(t *testing.T) {
	cases := []struct {
		name      string
		revisions []uint32
		running   uint32
		keep      int
		want      []uint32 // 期望被保留的版本
		notWant   []uint32 // 期望被裁掉的版本
	}{
		{
			name:      "版本数不足时全部保留",
			revisions: []uint32{1, 2},
			running:   2,
			keep:      3,
			want:      []uint32{1, 2},
		},
		{
			name:      "恰好等于保留数",
			revisions: []uint32{1, 2, 3},
			running:   3,
			keep:      3,
			want:      []uint32{1, 2, 3},
		},
		{
			name:      "超过保留数时只留最近 3 个",
			revisions: []uint32{1, 2, 3, 4, 5},
			running:   5,
			keep:      3,
			want:      []uint32{3, 4, 5},
			notWant:   []uint32{1, 2},
		},
		{
			// 这是最容易写错的一条：回滚到最老版本后，最老的正在运行，
			// 只按数字裁剪会把它删掉，下一次重启立刻踩空。
			name:      "运行中是最老版本时必须保留",
			revisions: []uint32{1, 2, 3, 4, 5},
			running:   1,
			keep:      3,
			want:      []uint32{1, 3, 4, 5},
			notWant:   []uint32{2},
		},
		{
			name:      "运行中已在前 N 内时不重复计算",
			revisions: []uint32{1, 2, 3, 4},
			running:   4,
			keep:      3,
			want:      []uint32{2, 3, 4},
			notWant:   []uint32{1},
		},
		{
			name:      "无序输入也要按版本号取最近",
			revisions: []uint32{3, 1, 5, 2, 4},
			running:   5,
			keep:      2,
			want:      []uint32{4, 5},
			notWant:   []uint32{1, 2, 3},
		},
		{
			name:      "没有运行版本时只按最近 N 个",
			revisions: []uint32{1, 2, 3, 4},
			running:   0,
			keep:      2,
			want:      []uint32{3, 4},
			notWant:   []uint32{1, 2},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := RetainSet(tc.revisions, tc.running, tc.keep)
			for _, rev := range tc.want {
				if !got[rev] {
					t.Fatalf("版本 r%d 应被保留，实际保留集合=%v", rev, got)
				}
			}
			for _, rev := range tc.notWant {
				if got[rev] {
					t.Fatalf("版本 r%d 应被裁掉，实际保留集合=%v", rev, got)
				}
			}
		})
	}
}

// TestRetainSetDoesNotMutateInput 断言 RetainSet 不修改调用方切片。
func TestRetainSetDoesNotMutateInput(t *testing.T) {
	in := []uint32{3, 1, 2}
	_ = RetainSet(in, 1, 2)
	if in[0] != 3 || in[1] != 1 || in[2] != 2 {
		t.Fatalf("入参被修改: %v", in)
	}
}

// TestRetainSetKeepFloor 断言 keep < 1 时至少保留 1 个，避免「全删」。
func TestRetainSetKeepFloor(t *testing.T) {
	got := RetainSet([]uint32{1, 2, 3}, 0, 0)
	if len(got) != 1 || !got[3] {
		t.Fatalf("keep=0 时应退化为保留最新 1 个，实际 %v", got)
	}
}
