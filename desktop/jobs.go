package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/egoist/mygo/ui"
	"go-harness/tui/client"
)

const jobLogBytes = 64 << 10

type jobLogView struct {
	sessionID                         string
	job                               client.JobView
	stream                            client.Stream
	text, note                        string
	loading, ended, clipped, stopping bool
}

type jobLogFrame struct {
	Type   string
	Job    client.JobView
	Lossy  bool
	Chunks []struct {
		Text      string
		GapBefore bool
	}
}

func (a *desktop) closeJobLog() {
	if a.jobLog != nil && a.jobLog.stream != nil {
		a.jobLog.stream.Close()
	}
	a.jobLog = nil
}

func (a *desktop) openJobLog(sessionID string, job client.JobView) {
	a.closeJobLog()
	from := max(job.Output.Earliest, job.Output.Total-jobLogBytes)
	log := &jobLogView{sessionID: sessionID, job: job, loading: true, clipped: from > 0}
	a.jobLog = log
	stream, err := a.store.Transport().Open("job/follow", map[string]any{
		"sessionId": sessionID, "jobId": job.ID, "from": from,
	})
	if err != nil {
		log.loading, log.ended, log.note = false, true, err.Error()
		return
	}
	log.stream = stream
	go a.readJobLog(log, stream)
}

func (a *desktop) readJobLog(log *jobLogView, stream client.Stream) {
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	var pending []client.StreamItem
	publish := func() {
		if len(pending) == 0 {
			return
		}
		batch := pending
		pending = nil
		done := make(chan struct{})
		a.win.Update(func() {
			defer close(done)
			if a.closed || a.jobLog != log {
				return
			}
			for _, item := range batch {
				log.apply(item)
			}
		})
		select {
		case <-done:
		case <-a.stop:
		}
	}
	for {
		select {
		case <-a.stop:
			return
		case item, ok := <-stream.Items():
			if !ok {
				pending = append(pending, client.StreamItem{End: true})
				publish()
				return
			}
			pending = append(pending, item)
			if item.End || len(pending) >= 24 {
				publish()
			}
			if item.End {
				return
			}
		case <-tick.C:
			publish()
		}
	}
}

func (l *jobLogView) apply(item client.StreamItem) {
	if item.End {
		if item.Err != nil {
			l.note = item.Err.Error()
		} else if l.loading || l.job.Status == "running" || l.job.Status == "stopping" {
			l.note = tr("日志连接已中断")
		}
		l.loading, l.ended = false, true
		return
	}
	var frame jobLogFrame
	if json.Unmarshal(item.Value, &frame) != nil {
		return
	}
	switch frame.Type {
	case "opened", "status":
		if frame.Job.ID == l.job.ID {
			l.job, l.loading = frame.Job, false
		}
	case "output":
		var batch strings.Builder
		for _, chunk := range frame.Chunks {
			if chunk.GapBefore {
				batch.WriteString(tr("\n[… 中间有缺失输出 …]\n"))
			}
			batch.WriteString(chunk.Text)
		}
		next := l.text + batch.String()
		if len(next) > jobLogBytes {
			start := len(next) - jobLogBytes
			for start < len(next) && !utf8.RuneStart(next[start]) {
				start++
			}
			next = strings.Clone(next[start:])
			l.clipped = true
		}
		l.text = next
		l.clipped = l.clipped || frame.Lossy
	}
}

func jobStatus(status string) string {
	switch status {
	case "running":
		return tr("运行中")
	case "stopping":
		return tr("正在停止")
	case "completed":
		return tr("已完成")
	case "failed":
		return tr("失败")
	case "killed":
		return tr("已停止")
	default:
		return status
	}
}

func (a *desktop) renderJobs(c *ui.Context, sessionID string) {
	if !a.store.Transport().Has("job/follow") {
		return
	}
	ui.Text(c, tr("后台任务")).FontWeight(650)
	if len(a.store.Jobs) == 0 && a.jobLog == nil {
		small(c, tr("当前会话暂无后台任务"))
	}
	for _, job := range a.store.Jobs {
		ui.Column(c.Key(job.ID)).FillWidth().Gap(5).Children(func() {
			log := a.jobLog
			selected := log != nil && log.job.ID == job.ID
			mark := "▸ "
			if selected {
				mark = "▾ "
			}
			status, color := jobStatus(job.Status), c.Theme().TextMuted
			switch job.Status {
			case "running", "completed":
				color = c.Theme().Success
			case "failed":
				color = c.Theme().Danger
			}
			button := sidebarButton(c, mark+job.Label+" · "+status).FillWidth().Padding(5, 4).Tooltip(job.ID)
			button.Children(func() {
				ui.Text(c, job.Label).MinWidth(0).Grow(1).MaxLines(1).Ellipsis("…").FontWeight(600)
				ui.Text(c, status).Shrink(0).TextColor(color).FontSize(11)
				ui.Text(c, mark).Shrink(0).TextColor(c.Theme().TextMuted)
			})
			if button.Clicked() {
				if selected {
					a.closeJobLog()
				} else {
					a.openJobLog(sessionID, job)
				}
				return
			}
			if selected {
				a.renderJobLog(c, log, job.Status)
			}
		})
	}
	if log := a.jobLog; log != nil {
		for _, job := range a.store.Jobs {
			if job.ID == log.job.ID {
				return
			}
		}
		if ghost(c, "▾ "+log.job.Label+tr(" · 关闭日志")).FillWidth().Clicked() {
			a.closeJobLog()
		} else {
			a.renderJobLog(c, log, "")
		}
	}
}

func (a *desktop) renderJobLog(c *ui.Context, l *jobLogView, rosterStatus string) {
	small(c, jobStatus(l.job.Status))
	if l.job.Progress != "" {
		small(c, l.job.Progress)
	}
	if l.job.Detail != "" {
		small(c, l.job.Detail)
	}
	if l.clipped {
		small(c, tr("显示保留的日志末尾"))
	}
	switch {
	case l.loading:
		small(c, tr("正在加载任务日志…"))
	case l.text == "":
		small(c, tr("暂无输出"))
	default:
		ui.Scroll(c).Height(200).FillWidth().Children(func() {
			ui.Text(c, l.text).Selectable().FillWidth().Font("Consolas").FontSize(12)
		})
	}
	if l.note != "" {
		ui.Text(c, l.note).Selectable().TextColor(c.Theme().Danger)
	}
	ui.Row(c).Gap(6).Wrap().Children(func() {
		if l.ended && l.note != "" && rosterStatus != "" && ui.Button(c, tr("重连日志")).Clicked() {
			for _, job := range a.store.Jobs {
				if job.ID == l.job.ID {
					a.openJobLog(l.sessionID, job)
					break
				}
			}
		}
		if rosterStatus == "running" && ui.Button(c, tr("停止任务")).Disabled(l.stopping).Clicked() {
			l.stopping = true
			l.note = ""
			var res struct{ Outcome string }
			a.call("job/kill", map[string]string{"sessionId": l.sessionID, "jobId": l.job.ID}, &res, func(err error) {
				if err != nil {
					l.stopping = false
					l.note = fmt.Sprintf(tr("停止任务失败 · %v"), err)
				}
			})
		}
	})
}
