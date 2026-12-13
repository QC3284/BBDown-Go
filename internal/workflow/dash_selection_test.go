package workflow

import (
	"strings"
	"testing"

	"github.com/QC3284/BBDown-Go/internal/entity"
)

// 本文件按上游 v1.7.12 BBDown.Tests/DashTrackSelectionTests.cs 逐条改写：
// 每条用例对应一个上游 commit 的行为断言语义（ffc0905 / c1a02a0 / 5faab20 / 3596c05），
// 用我们自己的 entity.Video / entity.Audio 夹具驱动。

func dashTestVideo(id, codecs, res, fps string, bandwidth int64, url string) entity.Video {
	return entity.Video{ID: id, Codecs: codecs, Res: res, FPS: fps, Bandwidth: bandwidth, BaseURL: url, Dur: 100}
}

func dashTestAudio(id, codecs string, bandwidth int64, url string) entity.Audio {
	return entity.Audio{ID: id, Codecs: codecs, Bandwidth: bandwidth, BaseURL: url, Dur: 100}
}

func dashTestResult(videos []entity.Video, audios []entity.Audio) *entity.ParsedResult {
	return &entity.ParsedResult{VideoTracks: videos, AudioTracks: audios}
}

// TestDashTrackSelectionResolve 复刻上游 11 条选择/重试矩阵。
func TestDashTrackSelectionResolve(t *testing.T) {
	const (
		stdRes = "1920x1080"
		stdFPS = "30"
	)
	hev := "hev1.1.6"
	avc := "avc1.640032"
	aac := "mp4a.40.2"
	ec3 := "ec-3"

	cases := []struct {
		name        string
		initialV    []entity.Video
		initialA    []entity.Audio
		chooseV     int
		chooseA     int
		retriedV    []entity.Video
		retriedA    []entity.Audio
		wantV       int
		wantA       int
		wantErrPart string
	}{
		{
			// ffc0905：轨道重排 + 媒体地址整体刷新后，仍按身份绑定回用户选的那一条。
			name: "重排与地址刷新按身份绑定（ffc0905）",
			initialV: []entity.Video{
				dashTestVideo("80", avc, stdRes, stdFPS, 2000, "https://media.example/attempt1/avc-2000.m4s"),
				dashTestVideo("80", hev, stdRes, stdFPS, 1500, "https://media.example/attempt1/hev-1500.m4s"),
			},
			initialA: []entity.Audio{
				dashTestAudio("30280", aac, 132, "https://media.example/attempt1/30280.m4s"),
				dashTestAudio("30232", ec3, 192, "https://media.example/attempt1/30232.m4s"),
			},
			chooseV: 1,
			chooseA: 1,
			retriedV: []entity.Video{
				dashTestVideo("80", hev, stdRes, stdFPS, 1800, "https://media.example/attempt2/hev-1800.m4s"),
				dashTestVideo("80", avc, stdRes, stdFPS, 2000, "https://media.example/attempt2/avc-2000.m4s"),
				dashTestVideo("80", hev, stdRes, stdFPS, 1500, "https://media.example/attempt2/hev-1500.m4s"),
			},
			retriedA: []entity.Audio{
				dashTestAudio("30280", aac, 132, "https://media.example/attempt2/30280.m4s"),
				dashTestAudio("30232", ec3, 192, "https://media.example/attempt2/30232.m4s"),
			},
			wantV: 2, wantA: 1,
		},
		{
			// ffc0905：身份唯一时允许码率刷新（同一编码的新码率）。
			name: "身份唯一时码率可刷新（ffc0905）",
			initialV: []entity.Video{
				dashTestVideo("80", avc, stdRes, stdFPS, 2000, "https://media.example/attempt1/avc-2000.m4s"),
				dashTestVideo("80", hev, stdRes, stdFPS, 1500, "https://media.example/attempt1/hev-1500.m4s"),
			},
			initialA: []entity.Audio{
				dashTestAudio("30280", aac, 132, "https://media.example/attempt1/30280.m4s"),
				dashTestAudio("30232", ec3, 192, "https://media.example/attempt1/30232.m4s"),
			},
			chooseV: 1, chooseA: 1,
			retriedV: []entity.Video{
				dashTestVideo("80", avc, stdRes, stdFPS, 1800, "https://media.example/attempt2/avc-1800.m4s"),
				dashTestVideo("80", hev, stdRes, stdFPS, 1600, "https://media.example/attempt2/hev-1600.m4s"),
			},
			retriedA: []entity.Audio{
				dashTestAudio("30280", aac, 140, "https://media.example/attempt2/30280.m4s"),
				dashTestAudio("30232", ec3, 200, "https://media.example/attempt2/30232.m4s"),
			},
			wantV: 1, wantA: 1,
		},
		{
			// 5faab20：同一身份下存在等码率替代项时，绝不凭码率猜。
			name: "等码率歧义时显式失败（5faab20）",
			initialV: []entity.Video{
				dashTestVideo("80", hev, stdRes, stdFPS, 1500, "https://media.example/attempt1/hev-1500.m4s"),
				dashTestVideo("80", hev, stdRes, stdFPS, 2000, "https://media.example/attempt1/hev-2000.m4s"),
			},
			chooseV: 0,
			retriedV: []entity.Video{
				dashTestVideo("80", hev, stdRes, stdFPS, 1800, "https://media.example/attempt2/hev-1800.m4s"),
			},
			wantErrPart: "重试时未找到之前选择的视频流",
		},
		{
			// 5faab20：重试后才出现两条等码率同身份轨道 —— 无法判定也不猜。
			name: "重试后新出现等码率歧义也不猜（5faab20）",
			initialV: []entity.Video{
				dashTestVideo("80", hev, stdRes, stdFPS, 1500, "https://media.example/attempt1/hev-1500.m4s"),
			},
			chooseV: 0,
			retriedV: []entity.Video{
				dashTestVideo("80", hev, stdRes, stdFPS, 1500, "https://media.example/attempt2/hev-a.m4s"),
				dashTestVideo("80", hev, stdRes, stdFPS, 1500, "https://media.example/attempt2/hev-b.m4s"),
			},
			wantErrPart: "重试时未找到之前选择的视频流",
		},
		{
			// 5faab20：等码率跨 CDN（主机、签名都刷新）时按 Path+Query 媒体身份绑定。
			name: "等码率跨 CDN 与签名刷新按媒体身份绑定（5faab20）",
			initialA: []entity.Audio{
				dashTestAudio("30232", ec3, 128, "https://old.example/audio.m4s?track=2&lang=en&deadline=10"),
			},
			chooseA: 0,
			retriedA: []entity.Audio{
				dashTestAudio("30232", ec3, 128, "https://new.example/audio.m4s?track=1&sign=new"),
				dashTestAudio("30232", ec3, 128, "https://another.example/audio.m4s?lang=en&track=2&sign=new"),
			},
			wantA: 1,
		},
		{
			// 5faab20：同一资源的多 CDN 重复行不算替代项，码率刷新后仍可绑定。
			name: "同资源重复行不算歧义（5faab20）",
			initialA: []entity.Audio{
				dashTestAudio("30232", ec3, 128, "https://old.example/audio.m4s"),
				dashTestAudio("30232", ec3, 128, "https://alias.example/audio.m4s"),
			},
			chooseA: 0,
			retriedA: []entity.Audio{
				dashTestAudio("30232", ec3, 130, "https://new.example/audio.m4s"),
				dashTestAudio("30232", ec3, 130, "https://alias.example/audio.m4s"),
			},
			wantA: 0,
		},
		{
			// 5faab20：手选资源消失时，不能拿另一条等码率轨道顶替。
			name: "选中资源消失时不拿等码率轨道顶替（5faab20）",
			initialA: []entity.Audio{
				dashTestAudio("30232", ec3, 128, "https://media.example/audio.m4s?track=2"),
				dashTestAudio("30232", ec3, 128, "https://media.example/audio.m4s?track=1"),
			},
			chooseA: 0,
			retriedA: []entity.Audio{
				dashTestAudio("30232", ec3, 128, "https://media.example/audio.m4s?track=1"),
			},
			wantErrPart: "重试时未找到之前选择的音频流",
		},
		{
			// 3596c05：媒体身份命中优先于码率刷新（旧算法会选码率相同但资源不同的轨道）。
			name: "稳定媒体优先于刷新码率（3596c05）",
			initialA: []entity.Audio{
				dashTestAudio("30232", ec3, 128, "https://media.example/audio.m4s?track=2"),
				dashTestAudio("30232", ec3, 128, "https://media.example/audio.m4s?track=1"),
			},
			chooseA: 0,
			retriedA: []entity.Audio{
				dashTestAudio("30232", ec3, 128, "https://media.example/audio.m4s?track=1"),
				dashTestAudio("30232", ec3, 130, "https://media.example/audio.m4s?track=2"),
			},
			wantA: 1,
		},
		{
			// c1a02a0：手选视频消失 -> 显式失败（而不是退回 0 号轨道）。
			name: "手选视频消失时显式失败（c1a02a0）",
			initialV: []entity.Video{
				dashTestVideo("80", avc, stdRes, stdFPS, 2000, "https://media.example/attempt1/avc-2000.m4s"),
			},
			chooseV: 0,
			retriedA: []entity.Audio{
				dashTestAudio("30280", aac, 132, "https://media.example/attempt2/30280.m4s"),
			},
			wantErrPart: "重试时未找到之前选择的视频流",
		},
		{
			name: "手选音频消失时显式失败（c1a02a0）",
			initialA: []entity.Audio{
				dashTestAudio("30232", ec3, 192, "https://media.example/attempt1/30232.m4s"),
			},
			chooseA: 0,
			retriedV: []entity.Video{
				dashTestVideo("80", avc, stdRes, stdFPS, 2000, "https://media.example/attempt2/avc-2000.m4s"),
			},
			wantErrPart: "重试时未找到之前选择的音频流",
		},
		{
			// ffc0905：仅音频手选（没有视频菜单）也要能按身份绑定。
			name: "仅音频手选按身份绑定（ffc0905）",
			initialA: []entity.Audio{
				dashTestAudio("30280", aac, 132, "https://media.example/attempt1/30280.m4s"),
				dashTestAudio("30232", ec3, 192, "https://media.example/attempt1/30232.m4s"),
			},
			chooseA: 1,
			retriedA: []entity.Audio{
				dashTestAudio("30280", aac, 132, "https://media.example/attempt2/30280.m4s"),
				dashTestAudio("30232", ec3, 192, "https://media.example/attempt2/30232.m4s"),
			},
			wantA: 1,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			initial := dashTestResult(c.initialV, c.initialA)
			sel := newDashTrackSelection(initial, c.chooseV, c.chooseA)
			if sel.dubbingAudioIndex != c.chooseA {
				t.Fatalf("配音音频下标应保留菜单原值 %d，实际 %d", c.chooseA, sel.dubbingAudioIndex)
			}
			retried := dashTestResult(c.retriedV, c.retriedA)
			gotV, gotA, err := sel.resolve(retried)
			if c.wantErrPart != "" {
				if err == nil || !strings.Contains(err.Error(), c.wantErrPart) {
					t.Fatalf("期望错误包含 %q，实际 err=%v（解出 (%d,%d)）", c.wantErrPart, err, gotV, gotA)
				}
				return
			}
			if err != nil {
				t.Fatalf("resolve 意外失败: %v", err)
			}
			if gotV != c.wantV || gotA != c.wantA {
				t.Errorf("resolve = (%d,%d)，期望 (%d,%d)", gotV, gotA, c.wantV, c.wantA)
			}
		})
	}
}

// TestDashMediaIdentity 钉住媒体身份口径：只看 Path+Query、剥离签名参数、不看主机/协议。
func TestDashMediaIdentity(t *testing.T) {
	cases := []struct{ name, url, want string }{
		{name: "空地址无身份", url: "", want: ""},
		{name: "相对地址无身份", url: "audio.m4s?track=2", want: ""},
		{name: "根路径退化为空", url: "https://media.example/", want: ""},
		{name: "剥离签名参数", url: "https://media.example/audio.m4s?track=2&deadline=10&sign=x", want: "/audio.m4s?track=2"},
		{name: "仅签名参数时只剩路径", url: "https://media.example/audio.m4s?deadline=1&wts=2", want: "/audio.m4s"},
		{name: "非签名参数排序", url: "https://media.example/audio.m4s?track=2&lang=en", want: "/audio.m4s?lang=en&track=2"},
		{name: "协议相对地址", url: "//media.example/audio.m4s?track=2", want: "/audio.m4s?track=2"},
		{name: "主机不同身份相同", url: "https://another.example/audio.m4s?lang=en&track=2", want: "/audio.m4s?lang=en&track=2"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := dashMediaIdentity(c.url); got != c.want {
				t.Errorf("dashMediaIdentity(%q) = %q，期望 %q", c.url, got, c.want)
			}
		})
	}
}
