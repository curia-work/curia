package usage

import (
	"context"
	"database/sql"
	"encoding/binary"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	_ "modernc.org/sqlite"
)

// PBField is a single decoded protobuf wire field.
type PBField struct {
	Num  uint64
	Wire uint64
	Val  uint64
	Raw  []byte
}

// DecodeProtobuf decodes raw protobuf wire bytes into a slice of fields.
func DecodeProtobuf(buf []byte) ([]PBField, bool) {
	if len(buf) == 0 {
		return nil, true
	}
	i, n := 0, len(buf)
	var out []PBField
	for i < n {
		var tag uint64
		var shift uint
		for {
			if i >= n || shift > 63 {
				return nil, false
			}
			b := buf[i]
			i++
			tag |= uint64(b&0x7f) << shift
			if b&0x80 == 0 {
				break
			}
			shift += 7
		}
		fn := tag >> 3
		wt := tag & 7
		if fn == 0 {
			return nil, false
		}
		switch wt {
		case 0:
			var val uint64
			shift = 0
			for {
				if i >= n || shift > 63 {
					return nil, false
				}
				b := buf[i]
				i++
				val |= uint64(b&0x7f) << shift
				if b&0x80 == 0 {
					break
				}
				shift += 7
			}
			out = append(out, PBField{Num: fn, Wire: 0, Val: val})
		case 1:
			if i+8 > n {
				return nil, false
			}
			out = append(out, PBField{Num: fn, Wire: 1, Val: binary.LittleEndian.Uint64(buf[i : i+8])})
			i += 8
		case 2:
			var ln uint64
			shift = 0
			for {
				if i >= n || shift > 63 {
					return nil, false
				}
				b := buf[i]
				i++
				ln |= uint64(b&0x7f) << shift
				if b&0x80 == 0 {
					break
				}
				shift += 7
			}
			if ln > uint64(n-i) {
				return nil, false
			}
			out = append(out, PBField{Num: fn, Wire: 2, Raw: buf[i : i+int(ln)]})
			i += int(ln)
		case 5:
			if i+4 > n {
				return nil, false
			}
			out = append(out, PBField{Num: fn, Wire: 5, Val: uint64(binary.LittleEndian.Uint32(buf[i : i+4]))})
			i += 4
		default:
			return nil, false
		}
	}
	return out, true
}

// PBString validates that b is printable ASCII UTF-8 and returns it as string.
func PBString(b []byte) string {
	if len(b) == 0 || !utf8.Valid(b) {
		return ""
	}
	for _, c := range b {
		if c < 32 || c >= 127 {
			return ""
		}
	}
	return string(b)
}

func fileInode(info os.FileInfo) uint64 {
	if st, ok := info.Sys().(*syscall.Stat_t); ok && st != nil {
		return st.Ino
	}
	return 0
}

type agyDBSig struct {
	ino      uint64
	mtimeNS  int64
	size     int64
	walMtime int64
	walSize  int64
}

// AgyDBRecord holds aggregated token usage parsed from an agy conversations/<sid>.db SQLite WAL database.
type AgyDBRecord struct {
	sig         agyDBSig
	Buckets     map[string][UsageParts]int64
	Totals      [UsageParts]int64
	LatestCtx   int64
	LatestModel string
	HasUsage    bool
}

func cloneAgyDBRecord(r *AgyDBRecord) *AgyDBRecord {
	if r == nil {
		return nil
	}
	cp := *r
	cp.Buckets = make(map[string][UsageParts]int64, len(r.Buckets))
	for k, v := range r.Buckets {
		cp.Buckets[k] = v
	}
	return &cp
}

func readAgyModelMap(ctx context.Context, db *sql.DB) map[int64]string {
	models := make(map[int64]string)
	rows, err := db.QueryContext(ctx, "SELECT data FROM gen_metadata WHERE data IS NOT NULL")
	if err != nil {
		return models
	}
	defer rows.Close()

	for rows.Next() {
		var blob []byte
		if rows.Scan(&blob) != nil {
			continue
		}
		top, ok := DecodeProtobuf(blob)
		if !ok {
			continue
		}
		var f1, f3 []byte
		for _, f := range top {
			if f.Wire == 2 {
				if f.Num == 1 {
					f1 = f.Raw
				} else if f.Num == 3 {
					f3 = f.Raw
				}
			}
		}
		hasEnum := false
		var enumID int64
		slug := ""
		if len(f1) > 0 {
			if sub, ok := DecodeProtobuf(f1); ok {
				for _, sf := range sub {
					if sf.Num == 4 && sf.Wire == 2 {
						if uSub, ok := DecodeProtobuf(sf.Raw); ok {
							for _, uf := range uSub {
								if uf.Num == 1 && uf.Wire == 0 {
									enumID = int64(uf.Val)
									hasEnum = true
								}
							}
						}
					} else if sf.Num == 19 && sf.Wire == 2 && slug == "" {
						slug = PBString(sf.Raw)
					}
				}
			}
		}
		if len(f3) > 0 {
			if sub, ok := DecodeProtobuf(f3); ok {
				for _, sf := range sub {
					if sf.Num == 28 && sf.Wire == 2 {
						if s := PBString(sf.Raw); s != "" {
							slug = s
						}
					}
				}
			}
		}
		if hasEnum && slug != "" {
			models[enumID] = slug
		}
	}
	return models
}

func localHourFromEpoch(tsSec int64, hasTS bool) string {
	if !hasTS || tsSec == 0 {
		return "unknown"
	}
	return time.Unix(tsSec, 0).In(time.Local).Format("2006-01-02T15")
}

func escapeSQLiteURIPath(p string) string {
	parts := strings.Split(filepath.ToSlash(p), "/")
	for i, seg := range parts {
		parts[i] = url.PathEscape(seg)
	}
	return strings.Join(parts, "/")
}

// ReadAgyDB reads and caches usage records from an agy SQLite WAL database (`conversations/<sid>.db`),
// deduplicating repeated responses by `resp_id` (field 7) and invalidating automatically whenever
// the main DB file or `-wal` sidecar changes.
func (c *Collector) ReadAgyDB(dbPath string) *AgyDBRecord {
	st, err := os.Stat(dbPath)
	if err != nil || !st.Mode().IsRegular() {
		return nil
	}
	return c.readAgyDBWithStat(dbPath, st)
}

// agyDBEffectiveModTime returns the newer modification time between dbPath and its optional `-wal` sidecar.
func agyDBEffectiveModTime(dbPath string, st os.FileInfo) time.Time {
	mod := st.ModTime()
	if wst, err := os.Stat(dbPath + "-wal"); err == nil && wst.ModTime().After(mod) {
		mod = wst.ModTime()
	}
	return mod
}

func (c *Collector) readAgyDBWithStat(dbPath string, st os.FileInfo) *AgyDBRecord {
	var walMtime, walSize int64
	if wst, err := os.Stat(dbPath + "-wal"); err == nil {
		walMtime = wst.ModTime().UnixNano()
		walSize = wst.Size()
	}
	sig := agyDBSig{
		ino:      fileInode(st),
		mtimeNS:  st.ModTime().UnixNano(),
		size:     st.Size(),
		walMtime: walMtime,
		walSize:  walSize,
	}

	c.mu.Lock()
	if cached, ok := c.agyDBCache[dbPath]; ok && cached.sig == sig {
		c.stats.CacheHits++
		c.mu.Unlock()
		return cloneAgyDBRecord(cached)
	}
	c.stats.DBOpens++
	c.mu.Unlock()

	dsn := fmt.Sprintf("file:%s?mode=ro&_pragma=busy_timeout(500)", escapeSQLiteURIPath(dbPath))
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil
	}
	defer db.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	models := readAgyModelMap(ctx, db)
	rows, err := db.QueryContext(ctx, "SELECT metadata FROM steps WHERE metadata IS NOT NULL ORDER BY idx")
	if err != nil {
		return nil
	}
	defer rows.Close()

	buckets := make(map[string][UsageParts]int64)
	var totals [UsageParts]int64
	var latestCtx int64
	latestModel := ""
	seenResp := make(map[string]bool)

	for rows.Next() {
		var meta []byte
		if rows.Scan(&meta) != nil {
			continue
		}
		mfs, ok := DecodeProtobuf(meta)
		if !ok {
			continue
		}
		var tsSec int64
		hasTS := false
		var usageBlob []byte
		for _, f := range mfs {
			if f.Num == 1 && f.Wire == 2 && !hasTS {
				if tfs, ok := DecodeProtobuf(f.Raw); ok {
					for _, tf := range tfs {
						if tf.Num == 1 && tf.Wire == 0 {
							tsSec = int64(tf.Val)
							hasTS = true
							break
						}
					}
				}
			} else if f.Num == 9 && f.Wire == 2 {
				usageBlob = f.Raw
			}
		}
		if len(usageBlob) == 0 {
			continue
		}
		ufs, ok := DecodeProtobuf(usageBlob)
		if !ok {
			continue
		}
		hasEnum := false
		var enumID, inp, out, cr int64
		var respID string
		for _, f := range ufs {
			if f.Wire == 0 {
				switch f.Num {
				case 1:
					enumID = int64(f.Val)
					hasEnum = true
				case 2:
					inp = int64(f.Val)
				case 3:
					out = int64(f.Val)
				case 5:
					cr = int64(f.Val)
				}
			} else if f.Wire == 2 && f.Num == 7 {
				respID = string(f.Raw)
			}
		}
		if respID != "" {
			if seenResp[respID] {
				continue
			}
			seenResp[respID] = true
		}
		if inp == 0 && out == 0 && cr == 0 {
			continue
		}
		model := ""
		if hasEnum {
			model = models[enumID]
		}
		if model != "" {
			latestModel = model
		}
		bucketModel := model
		if bucketModel == "" {
			if hasEnum {
				bucketModel = fmt.Sprintf("agy-model-%d", enumID)
			} else {
				bucketModel = "agy"
			}
		}
		hour := localHourFromEpoch(tsSec, hasTS)
		bkey := fmt.Sprintf("%s|%s|standard", hour, bucketModel)
		prev := buckets[bkey]
		prev[0] += inp
		prev[3] += cr
		prev[4] += out
		buckets[bkey] = prev

		totals[0] += inp
		totals[3] += cr
		totals[4] += out
		if inp != 0 || cr != 0 {
			latestCtx = inp + cr
		}
	}

	hasUsage := totals[0] != 0 || totals[1] != 0 || totals[2] != 0 || totals[3] != 0 || totals[4] != 0
	rec := &AgyDBRecord{
		sig:         sig,
		Buckets:     buckets,
		Totals:      totals,
		LatestCtx:   latestCtx,
		LatestModel: latestModel,
		HasUsage:    hasUsage,
	}

	c.mu.Lock()
	c.agyDBCache[dbPath] = rec
	if len(c.agyDBCache) > c.maxCache {
		for k := range c.agyDBCache {
			if k != dbPath {
				delete(c.agyDBCache, k)
				break
			}
		}
	}
	c.mu.Unlock()
	return cloneAgyDBRecord(rec)
}
