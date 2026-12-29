package httpapi

import (
	"context"
	_ "embed"
	"encoding/json"
	"log"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/mozillazg/go-pinyin"

	"github.com/amby/amby/server/internal/settings"
)

// pinyin_phrases.json 是 pypinyin 词组词库的精简子集（词组 → 去声调读音），
// 与 Python 版 pinyin_worker.sort_pinyin 的多音字判定口径保持一致。
//
//go:embed pinyin_phrases.json
var pinyinPhraseJSON []byte

var (
	pinyinOnce      sync.Once
	pinyinPhrases   map[string]string
	pinyinMaxPhrase int
)

func loadPinyinPhrases() {
	pinyinPhrases = map[string]string{}
	if err := json.Unmarshal(pinyinPhraseJSON, &pinyinPhrases); err != nil {
		pinyinPhrases = map[string]string{}
	}
	for k := range pinyinPhrases {
		if n := len([]rune(k)); n > pinyinMaxPhrase {
			pinyinMaxPhrase = n
		}
	}
}

var pinyinToneMap = strings.NewReplacer(
	"ā", "a", "á", "a", "ǎ", "a", "à", "a",
	"ē", "e", "é", "e", "ě", "e", "è", "e",
	"ī", "i", "í", "i", "ǐ", "i", "ì", "i",
	"ō", "o", "ó", "o", "ǒ", "o", "ò", "o",
	"ū", "u", "ú", "u", "ǔ", "u", "ù", "u",
	"ǖ", "v", "ǘ", "v", "ǚ", "v", "ǜ", "v", "ü", "v",
	"ń", "n", "ň", "n", "ǹ", "n", "ḿ", "m", "m̀", "m",
)

func pinyinNormalizeTone(p string) string {
	return pinyinToneMap.Replace(strings.ToLower(p))
}

func pinyinSingle(r rune, args pinyin.Args) string {
	if vals := pinyin.SinglePinyin(r, args); len(vals) > 0 {
		return pinyinNormalizeTone(vals[0])
	}
	return strings.ToLower(string(r))
}

// sortPinyin 与 Python pinyin_worker.sort_pinyin 同口径：词组优先去声调转拼音，
// 非汉字字符原样转小写，整串拼接后返回。
func sortPinyin(text string) string {
	if text == "" {
		return ""
	}
	pinyinOnce.Do(loadPinyinPhrases)
	args := pinyin.NewArgs()
	runes := []rune(text)
	var b strings.Builder
	for i := 0; i < len(runes); {
		hit := ""
		if pinyinMaxPhrase >= 2 {
			maxL := pinyinMaxPhrase
			if remain := len(runes) - i; remain < maxL {
				maxL = remain
			}
			for l := maxL; l >= 2; l-- {
				candidate := string(runes[i : i+l])
				if _, ok := pinyinPhrases[candidate]; ok {
					hit = candidate
					break
				}
			}
		}
		if hit != "" {
			b.WriteString(pinyinPhrases[hit])
			i += len([]rune(hit))
			continue
		}
		r := runes[i]
		if unicode.Is(unicode.Han, r) {
			b.WriteString(pinyinSingle(r, args))
		} else {
			b.WriteString(strings.ToLower(string(r)))
		}
		i++
	}
	return b.String()
}

// pinyinSortMemo 缓存「标题 → 排序键」：定义域是库内片名集合，无界缓存与 Python
// title_sort_key 的无界 @cache 同量级。请求路径只读持久表，缺失时用这里现算。
var pinyinSortMemo sync.Map

func pinyinSortKey(title string) string {
	if v, ok := pinyinSortMemo.Load(title); ok {
		return v.(string)
	}
	key := sortPinyin(title)
	pinyinSortMemo.Store(title, key)
	return key
}

const (
	pinyinSortNamespace = "pinyin.sort"
	pinyinBackfillChunk = 500
)

// backfillPinyinSort 为 media_item 中缺少 pinyin.sort 持久缓存的标题补算拼音并落表，
// 对应 Python 版 pinyin.backfill：只补缺口、不覆盖已有值。启动后在后台跑一次，
// 新条目的排序键由 pinyinSortKey 在进程内现算兜底，下次启动时再补进表里。
func (a *App) backfillPinyinSort(ctx context.Context) error {
	started := time.Now()
	titles, err := a.missingPinyinSortTitles(ctx)
	if err != nil {
		return err
	}
	if len(titles) == 0 {
		return nil
	}
	now := settings.FormatDBTime(time.Now().UTC())
	for start := 0; start < len(titles); start += pinyinBackfillChunk {
		if err := ctx.Err(); err != nil {
			return err
		}
		end := start + pinyinBackfillChunk
		if end > len(titles) {
			end = len(titles)
		}
		tx, err := a.DB.SQL.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		stmt, err := tx.PrepareContext(ctx, `INSERT INTO cache_entry (namespace, cache_key, payload, fetched_at) VALUES (?, ?, ?, ?)
ON CONFLICT(namespace, cache_key) DO UPDATE SET payload = excluded.payload, fetched_at = excluded.fetched_at`)
		if err != nil {
			_ = tx.Rollback()
			return err
		}
		for _, title := range titles[start:end] {
			if _, err := stmt.ExecContext(ctx, pinyinSortNamespace, title, pinyinSortKey(title), now); err != nil {
				_ = stmt.Close()
				_ = tx.Rollback()
				return err
			}
		}
		if err := stmt.Close(); err != nil {
			_ = tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	log.Printf("pinyin: 补算标题排序缓存 %d 条，用时 %.2fs", len(titles), time.Since(started).Seconds())
	return nil
}

func (a *App) missingPinyinSortTitles(ctx context.Context) ([]string, error) {
	rows, err := a.DB.SQL.QueryContext(ctx, `SELECT DISTINCT trim(title) FROM media_item WHERE trim(title) != ''`)
	if err != nil {
		return nil, err
	}
	titles := map[string]struct{}{}
	for rows.Next() {
		var title string
		if err := rows.Scan(&title); err != nil {
			_ = rows.Close()
			return nil, err
		}
		titles[title] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()

	cacheRows, err := a.DB.SQL.QueryContext(ctx, `SELECT cache_key FROM cache_entry WHERE namespace = ?`, pinyinSortNamespace)
	if err != nil {
		return nil, err
	}
	defer func() { _ = cacheRows.Close() }()
	for cacheRows.Next() {
		var key string
		if err := cacheRows.Scan(&key); err != nil {
			return nil, err
		}
		delete(titles, key)
	}
	if err := cacheRows.Err(); err != nil {
		return nil, err
	}
	missing := make([]string, 0, len(titles))
	for title := range titles {
		missing = append(missing, title)
	}
	sort.Strings(missing)
	return missing, nil
}

func (a *App) pinyinBackfillLoop() {
	defer a.bgWG.Done()
	if err := a.backfillPinyinSort(a.closeCtx); err != nil && a.closeCtx.Err() == nil {
		log.Printf("pinyin: 标题排序缓存补算失败: %v", err)
	}
}
