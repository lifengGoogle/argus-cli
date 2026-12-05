package textlog

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/lifengGoogle/argus-cli/internal/contract"
	"github.com/lifengGoogle/argus-cli/internal/executor/safepath"
	"github.com/lifengGoogle/argus-cli/internal/executor/source"
	"github.com/lifengGoogle/argus-cli/internal/executor/source/local"
)

// 哨兵错误：server 层按 §3.3 映射 HTTP 状态码。
var (
	ErrQueryTooBroad     = errors.New("查询超出扫描预算")
	ErrFormatUnsupported = errors.New("日志格式不受支持")
)

// minLinesForRatio 是格式错配判定的最小样本数，避免小窗口误报。
const minLinesForRatio = 10

// probeBlock 是首末行探测的读取块大小（T2.5：窗口外文件 0 扫描）。
const probeBlock = 64 * 1024

// matchRec 是一条命中记录（含续读游标所需的行尾偏移）。
type matchRec struct {
	e      *Entry
	offEnd int64
	lineNo int64
	file   string
}

// Querier 是查询语义唯一实现（ADR-13）：解析/过滤/预算/截断/游标/取消，
// 字节来源一律经 source.Source 抽象（local / ssh / 未来 db·http）。
type Querier struct {
	Reg          *source.Registry
	MaxLineBytes int64
}

// NewLocal 便捷构造：一期形态（本机路径查表）。测试与兼容场景用。
func NewLocal(baseDir string, devices map[string]string, maxLineBytes int64) (*Querier, error) {
	entries := make(map[string]*source.Entry, len(devices))
	for dev := range devices {
		abs, err := safepath.Resolve(devices, baseDir, dev)
		if err != nil {
			return nil, fmt.Errorf("device %q: %w", dev, err)
		}
		entries[dev] = &source.Entry{
			Src: local.New(),
			Ref: source.Ref{Device: dev, Access: source.AccessLocal, Path: abs},
		}
	}
	reg, err := source.NewRegistry(entries)
	if err != nil {
		return nil, err
	}
	return &Querier{Reg: reg, MaxLineBytes: maxLineBytes}, nil
}

// Execute 执行一次查询。错误一律为哨兵、*paramError 或 source 哨兵映射。
func (q *Querier) Execute(ctx context.Context, req contract.ExecuteRequest) (*contract.ExecuteSuccess, *contract.ExecuteError) {
	p := req.Params
	lim := req.Limits
	if lim.MaxScanBytes <= 0 || lim.MaxLines <= 0 || lim.Limit < 1 || lim.MaxParseErrorRatio <= 0 || lim.MaxParseErrorRatio > 1 {
		return nil, errExec(contract.CodeParamInvalid, "limits 非法")
	}
	if p.Order == "" {
		p.Order = "asc"
	}
	if p.Cursor != "" && (p.Start != "" || p.End != "") {
		// §3.1：cursor 与 start/end 互斥
		return nil, errExec(contract.CodeParamInvalid, "cursor 与 start/end 不可同时使用")
	}
	var cur *cursor
	if p.Cursor != "" {
		if len(p.Device) != 1 {
			return nil, errExec(contract.CodeParamInvalid, "cursor 仅支持单设备查询")
		}
		c, derr := decodeCursor(p.Cursor)
		if derr != nil {
			return nil, errExec(contract.CodeParamInvalid, derr.Error())
		}
		cur = &c
		// cursor 模式无时间窗，注入全量窗口；位置由游标偏移唯一决定
		p.Start = "1970-01-01T00:00:00Z"
		p.End = "2999-01-01T00:00:00Z"
	}
	f, err := NewFilter(p)
	if err != nil {
		return nil, errExec(contract.CodeParamInvalid, err.Error())
	}
	if len(p.Device) == 0 || len(p.Device) > 10 {
		return nil, errExec(contract.CodeParamInvalid, "device 数量必须在 1..10")
	}

	// 逐设备解析与预检；预检（预算/存在性）在任何扫描前完成（ADR-11 前置拒绝）。
	type devPlan struct {
		entry *source.Entry
		files []source.Ref
	}
	var plans []devPlan
	var budget int64
	var freshness time.Time
	fileMeta := map[string]fileMetaEntry{}
	for _, dev := range p.Device {
		if !safepath.ValidDeviceName(dev) {
			return nil, errExec(contract.CodeDeviceNotFound, "设备不存在")
		}
		entry, rerr := q.Reg.ResolveEntry(dev)
		if rerr != nil {
			return nil, mapSourceErr(rerr)
		}
		files, ferr := entry.Files(ctx)
		if ferr != nil {
			if cerr := ctx.Err(); cerr != nil {
				return nil, errExec(contract.CodeQueryTimeout, "查询超时")
			}
			return nil, mapSourceErr(ferr)
		}
		// 从游标文件开始续读（游标之前的文件已读完）
		if cur != nil {
			start := -1
			for i, ref := range files {
				if filepath.Base(ref.Path) == cur.F {
					start = i
					break
				}
			}
			if start < 0 {
				return nil, errExec(contract.CodeParamInvalid, "cursor 指向的文件不在查询范围")
			}
			files = files[start:]
		}
		// 预检：预算前置（P1-3）→ 窗口外交织文件剔除（T2.5）
		var kept []source.Ref
		for i, ref := range files {
			fi, stErr := entry.Stat(ctx, ref)
			if stErr != nil {
				if cerr := ctx.Err(); cerr != nil {
					return nil, errExec(contract.CodeQueryTimeout, "查询超时")
				}
				return nil, mapSourceErr(stErr)
			}
			fileMeta[ref.Path] = fileMetaEntry{fi: fi, trustM: entry.TrustFileMtime}
			consume := fi.Size
			if cur != nil && i == 0 {
				if rem := fi.Size - cur.O; rem > 0 {
					consume = rem
				} else {
					consume = 0
				}
			}
			// P1-3/AC-24：单文件内容量超过总预算 → probe 之前直接拒绝（零内容读取）
			if consume > lim.MaxScanBytes {
				return nil, errExec(contract.CodeQueryTooBroad,
					fmt.Sprintf("查询需扫描约 %d 字节，超出预算 %d 字节", consume, lim.MaxScanBytes))
			}
			lo, hi, perr := q.probe(ctx, entry, ref, fi)
			if perr != nil {
				if cerr := ctx.Err(); cerr != nil {
					return nil, errExec(contract.CodeQueryTimeout, "查询超时")
				}
				// 其余 probe 失败：保守保留文件（累计预算仍兜底）
			}
			if !lo.IsZero() && !hi.IsZero() {
				if hi.Before(f.Start) || lo.After(f.End) {
					continue // 窗口外文件：0 内容扫描（不计预算）
				}
			}
			budget += consume
			if budget > lim.MaxScanBytes {
				return nil, errExec(contract.CodeQueryTooBroad,
					fmt.Sprintf("查询需扫描约 %d 字节，超出预算 %d 字节", budget, lim.MaxScanBytes))
			}
			kept = append(kept, ref)
			if hi.After(freshness) {
				freshness = hi
			}
		}
		if len(kept) == 0 && cur == nil {
			continue // 设备在窗口内无日志，非错误（AC-12 空结果）
		}
		plans = append(plans, devPlan{entry: entry, files: kept})
	}
	if budget > lim.MaxScanBytes {
		return nil, errExec(contract.CodeQueryTooBroad,
			fmt.Sprintf("查询需扫描约 %d 字节，超出预算 %d 字节", budget, lim.MaxScanBytes))
	}
	if freshness.IsZero() {
		freshness = f.End
	}

	// 游标代际校验（二期 §6.1）：同名新文件 → 续读必失效。
	// mtime 指纹仅在 trust_remote_mtime 可信时参与（P2-2，§6.2）。
	if cur != nil {
		for _, ref := range fileMetaKeyPath(cur, fileMeta) {
			me := fileMeta[ref]
			sizeMismatch := cur.S != 0 && me.fi.Size != cur.S
			mtimeMismatch := cur.M != 0 && me.trustM && me.fi.ModTime.Unix() != cur.M
			if sizeMismatch || mtimeMismatch {
				return nil, errExec(contract.CodeParamInvalid, "游标已失效（日志文件已轮转），请重新查询")
			}
		}
	}

	// 扫描：asc 单设备可提前止步；desc 必须扫全窗口取尾部。
	var all []matchRec
	var stats contract.ExecStats
	single := len(plans) == 1 && len(plans[0].files) > 0
	earlyStop := false
	for _, pl := range plans {
		for fi, ref := range pl.files {
			var startOff, startLine int64
			if cur != nil && fi == 0 {
				startOff, startLine = cur.O, cur.L
			}
			recs, st, serr := q.scanFile(ctx, pl.entry, ref, f, lim, p.Order, startOff, startLine, pl.entry.Ref.Device)
			stats.ScannedLines += st.lines
			stats.ScannedBytes += int64(st.bytes)
			stats.ParseErrors += int(st.parseErrors)
			if serr != nil {
				if errors.Is(serr, context.DeadlineExceeded) || errors.Is(serr, context.Canceled) {
					return nil, errExec(contract.CodeQueryTimeout, "查询超时")
				}
				if errors.Is(serr, ErrQueryTooBroad) {
					return nil, errExec(contract.CodeQueryTooBroad, ErrQueryTooBroad.Error())
				}
				return nil, mapSourceErr(serr)
			}
			if single {
				// 单设备：跨文件全局 ring，恒保持 ≤ limit+1 且相邻（desc 取尾依赖该不变量）
				all = append(all, recs...)
				for len(all) > lim.Limit+1 {
					all = all[1:]
				}
				if p.Order == "asc" && len(all) == lim.Limit+1 {
					earlyStop = true // asc 已拿到 limit+1 条，后续无需再读
					break
				}
			} else {
				// 多设备：每设备各自 ≤ limit+1，合并后再全局截断
				all = append(all, recs...)
			}
		}
		if earlyStop && single {
			break
		}
	}

	// 格式错配判定（AC-12）：错误行比例超阈值 → LOG_FORMAT_UNSUPPORTED，而非空结果。
	if stats.ScannedLines >= minLinesForRatio &&
		float64(stats.ParseErrors) > lim.MaxParseErrorRatio*float64(stats.ScannedLines) {
		return nil, errExec(contract.CodeLogFormatUnsupported, ErrFormatUnsupported.Error())
	}

	// 截断与游标（ADR-5 + §6.1 代际指纹；mtime 指纹受 trust_remote_mtime 门控，P2-2）。
	var items []contract.LogEntry
	if single {
		if len(all) > lim.Limit {
			firstMeta := fileMeta[all[0].file]
			if p.Order == "desc" {
				stats.TruncatedSide = "head"
				descRecs(all[len(all)-lim.Limit:])
				items = ringToItems(all[len(all)-lim.Limit:], plans[0].entry.Ref.Device)
				stats.NextCursor = encodeCursor(cursor{
					F: filepath.Base(all[0].file), O: all[0].offEnd,
					S: firstMeta.fi.Size, M: mtimeIfTrusted(firstMeta),
					T: all[0].e.TSNorm, L: all[0].lineNo,
				})
			} else {
				stats.TruncatedSide = "tail"
				items = ringToItems(all[:lim.Limit], plans[0].entry.Ref.Device)
				last := all[lim.Limit-1]
				meta := fileMeta[last.file]
				stats.NextCursor = encodeCursor(cursor{
					F: filepath.Base(last.file), O: last.offEnd,
					S: meta.fi.Size, M: mtimeIfTrusted(meta),
					T: last.e.TSNorm, L: last.lineNo,
				})
			}
		} else {
			if p.Order == "desc" {
				descRecs(all)
			}
			items = ringToItems(all, plans[0].entry.Ref.Device)
		}
	} else {
		sort.SliceStable(all, func(i, j int) bool {
			if !all[i].e.TS.Equal(all[j].e.TS) {
				return all[i].e.TS.Before(all[j].e.TS)
			}
			if all[i].e.Device != all[j].e.Device {
				return all[i].e.Device < all[j].e.Device
			}
			return all[i].lineNo < all[j].lineNo
		})
		if p.Order == "desc" {
			reverseRecs(all)
		}
		if len(all) > lim.Limit {
			all = all[:lim.Limit]
			if p.Order == "desc" {
				stats.TruncatedSide = "head"
			} else {
				stats.TruncatedSide = "tail"
			}
			// ponytail: 多设备游标暂不支持（分设备游标树），v1 需要时按设备拆分查询
		}
		items = ringToItems(all, "")
	}
	if items == nil {
		items = []contract.LogEntry{}
	}
	return &contract.ExecuteSuccess{
		Items:           items,
		Stats:           stats,
		DataFreshnessTS: freshness.In(CST).Format("2006-01-02T15:04:05.000Z07:00"),
	}, nil
}

// fileMetaEntry 记录单文件的 stat 与 mtime 可信标记（游标代际校验用）。
type fileMetaEntry struct {
	fi     source.FileInfo
	trustM bool
}

// fileMetaKeyPath 取游标文件在 fileMeta 中的键（基名匹配）。
func fileMetaKeyPath(cur *cursor, meta map[string]fileMetaEntry) []string {
	for p := range meta {
		if filepath.Base(p) == cur.F {
			return []string{p}
		}
	}
	return nil
}

// mtimeIfTrusted 时钟可信才写入 mtime 代际指纹（P2-2）。
func mtimeIfTrusted(me fileMetaEntry) int64 {
	if !me.trustM {
		return 0
	}
	return me.fi.ModTime.Unix()
}

// mapSourceErr 把 source 哨兵映射为 contract 错误（ADR-16 映射表，禁止接入层产协议码）。
func mapSourceErr(err error) *contract.ExecuteError {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, source.ErrUnreachable):
		return errExec(contract.CodeSourceUnreachable, "目标设备的日志源暂时不可达")
	case errors.Is(err, source.ErrBusy):
		return errExec(contract.CodeConcurrencyLimited, "并发已满，请稍后重试")
	case errors.Is(err, source.ErrAuth), errors.Is(err, source.ErrHostKeyMismatch),
		errors.Is(err, source.ErrIsDir), errors.Is(err, source.ErrBastionPending):
		return errExec(contract.CodeLogSourceUnavail, "日志源不可用")
	case errors.Is(err, source.ErrNotFound):
		return errExec(contract.CodeDeviceNotFound, "设备不存在")
	default:
		return errExec(contract.CodeLogSourceUnavail, "日志源不可用")
	}
}

// scanFile 扫描单个文件，返回命中记录（asc 顺序）与统计。hitCap 表示命中数达到 limit+1（asc 提前止步）。
func (q *Querier) scanFile(ctx context.Context, e *source.Entry, ref source.Ref, f *Filter, lim contract.ExecLimits, order string, startOff, startLine int64, wantDevice string) ([]matchRec, scanStats, error) {
	rc, err := e.Open(ctx, ref, startOff)
	if err != nil {
		return nil, scanStats{}, fmt.Errorf("%w", err)
	}
	defer rc.Close()
	// ctx 取消 → 关闭底层读（local 关句柄 / ssh 关 session，AC-25 取消传播）
	go func() {
		<-ctx.Done()
		rc.Close()
	}()
	r := bufio.NewReaderSize(rc, 64*1024)
	var st scanStats
	var ring []matchRec
	capn := lim.Limit + 1
	lineNo := startLine
	for {
		if st.lines%1000 == 0 {
			select {
			case <-ctx.Done():
				return nil, st, ctx.Err()
			default:
			}
		}
		line, consumed, over, rerr := readLine(r, q.MaxLineBytes)
		st.bytes += consumed
		if over {
			st.lines++
			st.parseErrors++ // 超长行按 1 条格式错误计（AC-11），余量已丢弃
			if rerr != nil {
				break
			}
			continue
		}
		if rerr != nil {
			if len(line) == 0 {
				// 读错误可能来自 ctx 取消（local 关句柄 / ssh 关 session）：区分「取消」与「干净 EOF」
				if cerr := ctx.Err(); cerr != nil {
					return nil, st, cerr
				}
				break
			}
			// 末行无换行符，照常处理
		}
		st.lines++
		lineNo++
		trimmed := strings.TrimRight(string(line), "\r\n")
		if trimmed == "" {
			if rerr != nil {
				break
			}
			continue
		}
		// 字节预算运行时兜底（前置预检已拒绝绝大部分，ADR-11）
		if int64(st.bytes) > lim.MaxScanBytes || st.lines > lim.MaxLines {
			return nil, st, ErrQueryTooBroad
		}
		ent, ok := Parse(trimmed)
		if !ok {
			st.parseErrors++
			if rerr != nil {
				break
			}
			continue
		}
		if ent.Device != wantDevice {
			// 共享文件按行内 device 字段过滤，避免返回非目标设备日志
			if rerr != nil {
				break
			}
			continue
		}
		if !f.Match(ent, trimmed) {
			if rerr != nil {
				break
			}
			continue
		}
		ring = append(ring, matchRec{
			e: ent, offEnd: startOff + int64(st.bytes), lineNo: lineNo,
			file: ref.Path,
		})
		if len(ring) > capn { // 恒保持 ≤ limit+1，溢出丢最旧（desc 取尾需要）
			ring = ring[1:]
		}
		if len(ring) == capn && order == "asc" {
			// asc 提前止步：已确定 truncated=tail
			st.hitCap = true
			return ring, st, nil
		}
		if rerr != nil {
			break
		}
	}
	return ring, st, nil
}

type scanStats struct {
	lines       int64
	bytes       int
	parseErrors int64
	hitCap      bool
}

// readLine 读一行，超长返回 over=true 并丢弃余量；consumed 为实际消耗字节。
func readLine(r *bufio.Reader, max int64) (line []byte, consumed int, over bool, err error) {
	var buf []byte
	for {
		chunk, e := r.ReadSlice('\n')
		consumed += len(chunk)
		if over {
			if e == bufio.ErrBufferFull {
				continue
			}
			return nil, consumed, true, e // e 为 nil(找到换行) 或 io.EOF
		}
		buf = append(buf, chunk...)
		if e == bufio.ErrBufferFull {
			if int64(len(buf)) > max {
				over = true
				buf = nil
				continue
			}
			continue
		}
		return buf, consumed, false, e
	}
}

// probe 返回文件首/末行时间（T2.5：只读首行与末尾 64KB 块；经 Source 接入同样成立）。
// P1-3：错误向调用方透出（ctx 取消 → timeout 归类；其余由调用方保守保留文件）。
func (q *Querier) probe(ctx context.Context, e *source.Entry, ref source.Ref, fi source.FileInfo) (first, last time.Time, err error) {
	if fi.IsDir {
		return
	}
	// 首行
	rc, oerr := e.Open(ctx, ref, 0)
	if oerr != nil {
		if cerr := ctx.Err(); cerr != nil {
			return first, last, cerr
		}
		return first, last, oerr
	}
	r := bufio.NewReaderSize(rc, 64*1024)
	line, _, _, rerr := readLine(r, q.MaxLineBytes)
	if rerr == nil || len(line) > 0 {
		if ent, ok := Parse(strings.TrimRight(string(line), "\r\n")); ok {
			first = ent.TS
		}
	}
	rc.Close()
	if fi.Size == 0 {
		return
	}
	// 末尾 64KB 块
	blk := int64(probeBlock)
	if fi.Size < blk {
		blk = fi.Size
	}
	rc, err = e.Open(ctx, ref, fi.Size-blk)
	if err != nil {
		if cerr := ctx.Err(); cerr != nil {
			return first, last, cerr
		}
		return first, last, err
	}
	defer rc.Close()
	buf, rerr := io.ReadAll(io.LimitReader(rc, blk))
	if rerr != nil && len(buf) == 0 {
		if cerr := ctx.Err(); cerr != nil {
			return first, last, cerr
		}
		return first, last, rerr
	}
	last = lastLineTS(buf)
	return
}

// lastLineTS 从块内解析最后一条非空行的时间戳。
func lastLineTS(buf []byte) time.Time {
	// 从尾部找最后一个 '\n'，取其后内容；若以换行结尾则回退上一行
	end := len(buf)
	for end > 0 && (buf[end-1] == '\n' || buf[end-1] == '\r') {
		end--
	}
	if end == 0 {
		if ent, ok := Parse(strings.TrimRight(string(buf), "\r\n")); ok {
			return ent.TS
		}
		return time.Time{}
	}
	start := end
	for start > 0 && buf[start-1] != '\n' {
		start--
	}
	tail := strings.TrimRight(string(buf[start:end]), "\r\n")
	if ent, ok := Parse(tail); ok {
		return ent.TS
	}
	return time.Time{}
}

func ringToItems(recs []matchRec, device string) []contract.LogEntry {
	items := make([]contract.LogEntry, 0, len(recs))
	for _, r := range recs {
		dev := r.e.Device
		if device != "" {
			dev = device
		}
		items = append(items, contract.LogEntry{
			TS: r.e.TSNorm, Level: r.e.Level, Device: dev,
			Source: r.e.Source, Message: r.e.Message, LineNo: r.lineNo,
		})
	}
	return items
}

func reverseRecs(rs []matchRec) {
	for i, j := 0, len(rs)-1; i < j; i, j = i+1, j-1 {
		rs[i], rs[j] = rs[j], rs[i]
	}
}

// descRecs 原地反转命中记录（desc 输出 Newest-first 用）。
func descRecs(rs []matchRec) { reverseRecs(rs) }

func errExec(code, msg string) *contract.ExecuteError {
	return &contract.ExecuteError{Code: code, Message: msg}
}
