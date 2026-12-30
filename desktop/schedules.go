package main

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"go-harness/core/schedule"
)

type scheduleRow struct {
	record            schedule.ScheduleRecord
	sessionID, status string
}

func (r *scheduleRow) UnmarshalJSON(data []byte) error {
	var attrs struct{ SessionID, Status string }
	if err := json.Unmarshal(data, &attrs); err != nil {
		return err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	for _, key := range []string{"sessionId", "status", "lastDelivery"} {
		delete(fields, key)
	}
	record, err := json.Marshal(fields)
	if err != nil {
		return err
	}
	r.sessionID, r.status = attrs.SessionID, attrs.Status
	return json.Unmarshal(record, &r.record)
}

type schedulePanel struct {
	sessionID            string
	open, loading, dirty bool
	all                  bool
	rows                 []scheduleRow
	note                 string
	editor               *scheduleEditor
	history              *scheduleHistory
	remove               *scheduleRow
	deleting             bool
}

type scheduleEditor struct {
	row                                                    scheduleRow
	title, prompt                                          string
	rule, date, clock, zone, seconds, weekdays, expression string
	changeTiming, busy                                     bool
	note                                                   string
}

type scheduleHistory struct {
	row              scheduleRow
	records          []schedule.DeliveryRecord
	loading, clipped bool
	before, note     string
}

const (
	ruleOnce   = "指定日期和时间"
	ruleAfter  = "延迟一次"
	ruleEvery  = "固定间隔"
	ruleDaily  = "每天"
	ruleWeekly = "每周"
	ruleCron   = "Cron"
)

func (a *desktop) openSchedules(sessionID string) {
	p := &schedulePanel{open: true, sessionID: sessionID, all: sessionID == ""}
	if p.all {
		p.sessionID = a.focusID
	}
	a.schedules = p
	a.loadSchedules(p)
}

func (a *desktop) loadSchedules(p *schedulePanel) {
	if !p.open {
		return
	}
	if p.loading {
		p.dirty = true
		return
	}
	p.loading = true
	var rows []scheduleRow
	a.call("schedule/catalog", map[string]any{}, &rows, func(err error) {
		p.loading = false
		if a.schedules != p || !p.open {
			return
		}
		if err == nil {
			p.rows = rows
		} else {
			p.note = tr("加载调度失败 · ") + err.Error()
		}
		if p.dirty {
			p.dirty = false
			a.loadSchedules(p)
		}
	})
}

func (a *desktop) scheduleSessionLabel(id string) string {
	if conv := a.conversation(); conv != nil && conv.ID == id && conv.Title != "" {
		return conv.Title
	}
	for _, row := range a.recent {
		if row.SessionID == id {
			if title := row.SessionTitle(); title != "" {
				return title
			}
			break
		}
	}
	return id
}

func (a *desktop) renderSchedules(c *ui.Context) {
	p := a.schedules
	if p == nil {
		return
	}
	if !p.open {
		a.schedules = nil
		return
	}
	ui.Modal(c, &p.open, func() {
		ui.Column(c).Width(620).MaxWidth(620).Gap(10).Children(func() {
			switch {
			case p.editor != nil:
				a.renderScheduleEditor(c, p)
			case p.history != nil:
				a.renderScheduleHistory(c, p)
			case p.remove != nil:
				a.renderScheduleDelete(c, p)
			default:
				a.renderScheduleList(c, p)
			}
		})
	})
}

func (a *desktop) renderScheduleList(c *ui.Context, p *schedulePanel) {
	ui.Row(c).AlignItems(ui.Center).Gap(6).Children(func() {
		ui.Text(c, tr("会话调度")).FontSize(20).Bold()
		ui.Spacer(c)
		if ui.Button(c, tr("关闭")).Clicked() {
			p.open = false
		}
	})
	ui.Row(c).AlignItems(ui.Center).Gap(7).Children(func() {
		if ui.Button(c, tr("当前会话")).Disabled(!p.all || p.sessionID == "").Clicked() {
			p.all = false
		}
		if ui.Button(c, tr("全部会话")).Disabled(p.all).Clicked() {
			p.all = true
		}
		ui.Spacer(c)
		if p.sessionID != "" && a.store.Transport().Has("schedule/create") && !slices.Contains(a.projects.Archived, p.sessionID) &&
			ui.PrimaryButton(c, tr("为当前会话新建调度")).Clicked() {
			p.editor = newScheduleEditor(scheduleRow{sessionID: p.sessionID})
		}
	})
	small(c, tr("到时由运行中的 Harness 投递指令。"))
	if p.note != "" {
		ui.Text(c, p.note).Selectable().TextColor(c.Theme().Danger)
	}
	ui.Scroll(c).Height(360).FillWidth().Children(func() {
		ui.Column(c).FillWidth().Gap(8).Children(func() {
			var shown int
			for _, row := range p.rows {
				if !p.all && row.sessionID != p.sessionID {
					continue
				}
				shown++
				a.renderScheduleRow(c.Key(row.record.ID), p, row)
			}
			if shown == 0 {
				if p.loading {
					small(c, tr("正在加载调度…"))
				} else {
					small(c, tr("暂无调度"))
				}
			}
		})
	})
}

func scheduleName(r schedule.ScheduleRecord) string {
	if r.Title != "" {
		return r.Title
	}
	return ellipsis(r.Prompt, 56)
}

func scheduleTime(s, zone string) string {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return s
	}
	if zone != "" {
		if loc, err := time.LoadLocation(zone); err == nil {
			return t.In(loc).Format("2006-01-02 15:04:05") + " " + zone
		}
	}
	return t.Local().Format("2006-01-02 15:04:05 -07:00")
}

func scheduleRule(r schedule.ScheduleRecord) string {
	switch r.Kind {
	case schedule.KindAfter:
		return fmt.Sprintf(tr("延迟 %d 秒"), r.AfterSeconds)
	case schedule.KindEvery:
		return fmt.Sprintf(tr("每 %d 秒"), r.EverySeconds)
	case schedule.KindDaily:
		return tr("每天 ") + r.Time + " " + r.TimeZone
	case schedule.KindWeekly:
		return fmt.Sprintf(tr("每周 %v · %s %s"), r.Weekdays, r.Time, r.TimeZone)
	case schedule.KindCron:
		return r.Expression + " · " + r.TimeZone
	default:
		return tr("单次")
	}
}

func (a *desktop) renderScheduleRow(c *ui.Context, p *schedulePanel, row scheduleRow) {
	r := row.record
	ui.Column(c).FillWidth().Padding(10, 12).Gap(5).Radius(9).Border(1, c.Theme().Border).Children(func() {
		ui.Text(c, scheduleName(r)).FontWeight(650).MaxLines(1).Ellipsis("…").Tooltip(r.Prompt)
		if p.all {
			small(c, a.scheduleSessionLabel(row.sessionID))
		}
		small(c, scheduleRule(r))
		if row.status == schedule.StatusActive {
			small(c, tr("下次投递 · ")+scheduleTime(r.ScheduledAt, r.TimeZone))
		} else {
			small(c, tr("已结束 · ")+scheduleTime(r.ScheduledAt, r.TimeZone))
		}
		ui.Row(c).Gap(5).Children(func() {
			if ghost(c, tr("投递记录")).Clicked() {
				h := &scheduleHistory{row: row}
				p.history = h
				a.loadScheduleHistory(h)
			}
			if row.status == schedule.StatusActive && ghost(c, tr("编辑调度")).Clicked() {
				p.editor = newScheduleEditor(row)
			}
			if ghost(c, tr("删除调度")).Clicked() {
				p.remove = &row
			}
		})
	})
}

func newScheduleEditor(row scheduleRow) *scheduleEditor {
	r := row.record
	t := time.Now().Add(5 * time.Minute).UTC()
	if parsed, err := time.Parse(time.RFC3339Nano, r.ScheduledAt); err == nil {
		t = parsed.UTC()
	}
	d := &scheduleEditor{
		row: row, title: r.Title, prompt: r.Prompt, rule: ruleOnce,
		date: t.Format("2006-01-02"), clock: t.Format("15:04:05.999"), zone: "UTC",
		seconds: "300", weekdays: "1,3,5", expression: "0 9 * * 1-5",
		changeTiming: r.ID == "",
	}
	switch r.Kind {
	case schedule.KindEvery:
		d.rule, d.seconds = ruleEvery, strconv.FormatInt(r.EverySeconds, 10)
	case schedule.KindDaily:
		d.rule, d.clock, d.zone = ruleDaily, r.Time, r.TimeZone
	case schedule.KindWeekly:
		d.rule, d.clock, d.zone = ruleWeekly, r.Time, r.TimeZone
		days := make([]string, 0, len(r.Weekdays))
		for _, day := range r.Weekdays {
			days = append(days, strconv.Itoa(day))
		}
		d.weekdays = strings.Join(days, ",")
	case schedule.KindCron:
		d.rule, d.expression, d.zone = ruleCron, r.Expression, r.TimeZone
	}
	return d
}

func (d *scheduleEditor) selector() (kind, key string, value any, err error) {
	clock, zone := strings.TrimSpace(d.clock), strings.TrimSpace(d.zone)
	if len(clock) == 5 {
		clock += ":00"
	}
	switch d.rule {
	case ruleOnce:
		return schedule.KindAt, "at", map[string]string{"date": strings.TrimSpace(d.date), "time": clock, "time_zone": zone}, nil
	case ruleAfter, ruleEvery:
		n, parseErr := strconv.ParseInt(strings.TrimSpace(d.seconds), 10, 64)
		if parseErr != nil || n <= 0 {
			return "", "", nil, fmt.Errorf("%s", tr("秒数须为正整数"))
		}
		if d.rule == ruleAfter {
			return schedule.KindAfter, "after_seconds", n, nil
		}
		return schedule.KindEvery, "every_seconds", n, nil
	case ruleDaily:
		return schedule.KindDaily, "daily", map[string]string{"time": clock, "time_zone": zone}, nil
	case ruleWeekly:
		var days []int
		for _, part := range strings.Split(strings.ReplaceAll(d.weekdays, "，", ","), ",") {
			n, parseErr := strconv.Atoi(strings.TrimSpace(part))
			if parseErr != nil || n < 1 || n > 7 {
				return "", "", nil, fmt.Errorf("%s", tr("星期填写 1 到 7，以逗号分隔"))
			}
			days = append(days, n)
		}
		return schedule.KindWeekly, "weekly", map[string]any{"time": clock, "time_zone": zone, "weekdays": days}, nil
	case ruleCron:
		return schedule.KindCron, "cron", map[string]string{"expression": strings.TrimSpace(d.expression), "time_zone": zone}, nil
	}
	return "", "", nil, fmt.Errorf("%s", tr("请选择执行规则"))
}

func (a *desktop) renderScheduleEditor(c *ui.Context, p *schedulePanel) {
	d := p.editor
	title := tr("新建调度")
	if d.row.record.ID != "" {
		title = tr("编辑调度")
	}
	ui.Text(c, title).FontSize(20).Bold()
	small(c, tr("投递到 · ")+a.scheduleSessionLabel(d.row.sessionID))
	ui.TextInput(c, &d.title).Label(tr("调度名称")).Placeholder(tr("调度名称")).FillWidth().AutoFocus().Disabled(d.busy)
	ui.TextArea(c, &d.prompt).Label(tr("调度指令")).Placeholder(tr("到时发给会话的指令")).FillWidth().Height(85).Disabled(d.busy)
	if d.row.record.ID != "" {
		ui.Checkbox(c, &d.changeTiming, tr("调整执行时间")).Disabled(d.busy)
	}
	if d.changeTiming {
		a.renderScheduleTiming(c, d)
	}
	if d.note != "" {
		ui.Text(c, d.note).Selectable().TextColor(c.Theme().Danger)
	}
	ui.Row(c).Gap(6).Justify(ui.End).Children(func() {
		if ui.Button(c, tr("返回调度列表")).Disabled(d.busy).Clicked() {
			p.editor = nil
		}
		if ui.PrimaryButton(c, tr("保存调度")).Disabled(d.busy || strings.TrimSpace(d.title) == "" || strings.TrimSpace(d.prompt) == "").Clicked() {
			a.saveSchedule(p, d)
		}
	})
}

func (a *desktop) renderScheduleTiming(c *ui.Context, d *scheduleEditor) {
	rules := []string{ruleOnce, ruleEvery, ruleDaily, ruleWeekly, ruleCron}
	if d.row.record.ID == "" {
		rules = slices.Insert(rules, 1, ruleAfter)
	}
	ui.MenuButton(c, tr(d.rule), func(m *ui.Menu) {
		for _, rule := range rules {
			if m.Item(tr(rule)).Checked(rule == d.rule).Chosen() {
				d.rule = rule
			}
		}
	}).Label(tr("执行规则")).FillWidth().Disabled(d.busy)
	field := func(label, hint string, value *string) {
		small(c, label)
		ui.TextInput(c, value).Label(label).Placeholder(hint).FillWidth().Disabled(d.busy)
	}
	switch d.rule {
	case ruleAfter, ruleEvery:
		field(tr("秒数"), tr("例如 300"), &d.seconds)
	case ruleOnce, ruleDaily, ruleWeekly:
		if d.rule == ruleOnce {
			field(tr("日期"), "YYYY-MM-DD", &d.date)
		}
		if d.rule == ruleWeekly {
			field(tr("星期（周一为 1）"), tr("例如 1,3,5"), &d.weekdays)
		}
		field(tr("执行时间"), "HH:mm:ss", &d.clock)
		field(tr("时区"), tr("例如 Asia/Shanghai"), &d.zone)
	case ruleCron:
		field(tr("Cron 表达式"), tr("分 时 日 月 周"), &d.expression)
		field(tr("时区"), tr("例如 Asia/Shanghai"), &d.zone)
	}
}

func (a *desktop) saveSchedule(p *schedulePanel, d *scheduleEditor) {
	req := map[string]any{"sessionId": d.row.sessionID, "title": strings.TrimSpace(d.title), "prompt": strings.TrimSpace(d.prompt)}
	if d.row.record.ID != "" {
		req["id"], req["expected"] = d.row.record.ID, d.row.record
	}
	if d.changeTiming {
		kind, key, value, err := d.selector()
		if err != nil {
			d.note = err.Error()
			return
		}
		if d.row.record.ID == "" {
			req[key] = value
		} else {
			req["change"] = map[string]any{"kind": kind, key: value}
		}
	}
	d.busy, d.note = true, ""
	finish := func(err error) {
		d.busy = false
		if err != nil {
			d.note = err.Error()
			return
		}
		p.editor, p.note = nil, ""
		a.loadSchedules(p)
	}
	if d.row.record.ID == "" {
		a.call("schedule/create", req, nil, finish)
		return
	}
	var result struct{ Code, Message string }
	a.call("schedule/update", req, &result, func(err error) {
		if err == nil && result.Code != "" {
			msg := result.Message
			switch result.Code {
			case schedule.CodeConflict:
				msg = tr("此调度已更新。请返回列表，打开最新记录后再编辑。")
			case schedule.CodeEnded:
				msg = tr("此调度已结束。")
			case schedule.CodeNotFound:
				msg = tr("此调度已移除。")
			}
			if msg == "" {
				msg = result.Code
			}
			err = fmt.Errorf("%s", msg)
			a.loadSchedules(p)
		}
		finish(err)
	})
}

func (a *desktop) renderScheduleDelete(c *ui.Context, p *schedulePanel) {
	row := *p.remove
	ui.Text(c, tr("删除调度")).FontSize(20).Bold()
	ui.Text(c, tr("停止为「")+a.scheduleSessionLabel(row.sessionID)+tr("」投递「")+scheduleName(row.record)+tr("」。已经投递的消息保留在会话中。"))
	if p.note != "" {
		ui.Text(c, p.note).Selectable().TextColor(c.Theme().Danger)
	}
	ui.Row(c).Gap(6).Justify(ui.End).Children(func() {
		if ui.Button(c, tr("取消")).Disabled(p.deleting).Clicked() {
			p.remove, p.note = nil, ""
		}
		if ui.PrimaryButton(c, tr("确认删除调度")).Disabled(p.deleting).Clicked() {
			p.deleting, p.note = true, ""
			var res schedule.DeleteResult
			a.call("schedule/delete", map[string]any{"sessionId": row.sessionID, "id": row.record.ID}, &res, func(err error) {
				p.deleting = false
				switch {
				case err != nil:
					p.note = err.Error()
				case !res.Deleted && res.Code != schedule.CodeNotFound:
					p.note = tr("删除失败 · ") + res.Code
				default:
					p.remove = nil
					a.loadSchedules(p)
				}
			})
		}
	})
}

func (a *desktop) loadScheduleHistory(h *scheduleHistory) {
	h.loading, h.note = true, ""
	var res schedule.HistoryResult
	req := map[string]any{"sessionId": h.row.sessionID, "id": h.row.record.ID, "limit": 25}
	if h.before != "" {
		req["before"] = h.before
	}
	a.call("schedule/history", req, &res, func(err error) {
		h.loading = false
		switch {
		case err != nil:
			h.note = err.Error()
		case res.Code != "":
			h.note = tr("无法读取投递记录 · ") + res.Code
		default:
			h.records = append(h.records, res.Records...)
			h.before = res.NextBefore
			h.clipped = res.EarlierRecordsPruned || res.EarlierRecordsUnavailable
		}
	})
}

func (a *desktop) renderScheduleHistory(c *ui.Context, p *schedulePanel) {
	h := p.history
	ui.Text(c, tr("投递记录 · ")+scheduleName(h.row.record)).FontSize(20).Bold()
	small(c, tr("投递到 · ")+a.scheduleSessionLabel(h.row.sessionID))
	if h.loading {
		small(c, tr("正在读取投递记录…"))
	}
	if h.note != "" {
		ui.Text(c, h.note).Selectable().TextColor(c.Theme().Danger)
	}
	ui.Scroll(c).Height(330).FillWidth().Children(func() {
		ui.Column(c).FillWidth().Gap(8).Children(func() {
			if !h.loading && h.note == "" && len(h.records) == 0 {
				small(c, tr("暂无投递"))
			}
			for _, receipt := range h.records {
				ui.Column(c.Key(receipt.MessageID)).FillWidth().Padding(9).Gap(4).Border(1, c.Theme().Border).Radius(8).Children(func() {
					ui.Text(c, scheduleTime(receipt.DeliveredAt, h.row.record.TimeZone)).FontWeight(600)
					small(c, tr("计划 · ")+scheduleTime(receipt.ScheduledAt, h.row.record.TimeZone))
					if receipt.Prompt != "" {
						ui.Text(c, receipt.Prompt).Selectable()
					}
				})
			}
			if h.clipped && h.before == "" {
				small(c, tr("更早的部分投递记录已超出保留范围"))
			}
		})
	})
	ui.Row(c).Gap(6).Justify(ui.End).Children(func() {
		if (h.before != "" || h.note != "") && ui.Button(c, tr("读取更多记录")).Disabled(h.loading).Clicked() {
			a.loadScheduleHistory(h)
		}
		if ui.Button(c, tr("返回调度列表")).Clicked() {
			p.history = nil
		}
	})
}
