// 主题接口(§4.7)与 §8 主题文件/兼容自检:
// 内置主题(default-light/default-dark)编译进前端,此处登记元数据供列表与自检;
// 用户主题 <数据目录>/themes/*.json 放入即列出(Q6.1);
// 兼容性 = requires.api_count 数量校验(api 列表字段保留,当前不参与校验);
// 应用流程(Q6.3)= 先检查兼容性 → 致命仅报错不切换,其余立即生效并持久化。
package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"sshlive/internal/config"
	"sshlive/internal/notify"
)

// themeFile 是主题 JSON 文件的解析结构(§8 schema)。
type themeFile struct {
	Name     string            `json:"name"`
	Display  map[string]string `json:"display"`
	Version  int               `json:"version"`
	Vars     map[string]string `json:"vars"`
	Requires struct {
		APICount int      `json:"api_count"`
		API      []string `json:"api"` // 字段保留;当前仅 api_count 参与校验
	} `json:"requires"`
}

// compatInfo 是兼容性结果:level=ok|partial|fatal;count 致命为 -1,
// 部分兼容为缺失接口数(§5 theme-compatibility 字段同义)。
type compatInfo struct {
	Level string `json:"level"`
	Count int    `json:"count"`
}

// ThemeMeta 是列表项(§4.7 + ADR-0016 增补 vars)。
type ThemeMeta struct {
	Name          string            `json:"name"`
	Display       map[string]string `json:"display"`
	Active        bool              `json:"active"`
	Compatibility compatInfo        `json:"compatibility"`
	Vars          map[string]string `json:"vars,omitempty"`
}

// builtinThemes 内置主题元数据(vars 编译在前端,此处留空)。
var builtinThemes = []themeFile{
	{Name: "default-light", Display: map[string]string{"zh-hans": "默认-浅色", "zh-hant": "預設-淺色", "en-us": "Default Light"}},
	{Name: "default-dark", Display: map[string]string{"zh-hans": "默认-深色", "zh-hant": "預設-深色", "en-us": "Default Dark"}},
}

func (s *Server) handleThemes(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.listThemes())
}

// listThemes 汇总内置与用户主题;解析失败的用户主题以 fatal 状态列出(可见可诊断)。
func (s *Server) listThemes() []ThemeMeta {
	apiCount := len(routeTable)
	active := s.cfg().Theme

	metas := make([]ThemeMeta, 0, len(builtinThemes)+4)
	for _, tf := range builtinThemes {
		metas = append(metas, ThemeMeta{
			Name:          tf.Name,
			Display:       tf.Display,
			Active:        tf.Name == active,
			Compatibility: compatOf(tf, apiCount),
		})
	}

	entries, err := os.ReadDir(filepath.Join(s.deps.Dir, "themes"))
	if err == nil {
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
				continue
			}
			name := strings.TrimSuffix(e.Name(), ".json")
			tf, perr := readThemeFile(filepath.Join(s.deps.Dir, "themes", e.Name()))
			if perr != nil {
				metas = append(metas, ThemeMeta{
					Name:          name,
					Display:       map[string]string{"en-us": name},
					Active:        name == active,
					Compatibility: compatInfo{Level: "fatal", Count: -1},
				})
				continue
			}
			metas = append(metas, ThemeMeta{
				Name:          tf.Name,
				Display:       tf.Display,
				Active:        tf.Name == active,
				Compatibility: compatOf(tf, apiCount),
				Vars:          tf.Vars,
			})
		}
	}
	return metas
}

func (s *Server) handleThemeApply(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\\`) {
		writeErr(w, http.StatusBadRequest, "E_INVALID_PARAMS", "主题名非法: "+name)
		return
	}
	apiCount := len(routeTable)

	// 取主题定义:内置直接命中,用户主题读文件
	var tf themeFile
	found := false
	for _, b := range builtinThemes {
		if b.Name == name {
			tf, found = b, true
			break
		}
	}
	if !found {
		var err error
		tf, err = readThemeFile(filepath.Join(s.deps.Dir, "themes", name+".json"))
		if err != nil {
			// Q6.3:致命 → 仅报错、不切换、保持原主题
			s.PublishNotify("theme_fatal", notify.Error, "主题无法解析,未切换", time.Now())
			writeSoftErr(w, "E_THEME_FATAL", "主题无法解析,未切换: "+err.Error())
			return
		}
	}

	compat := compatOf(tf, apiCount)
	if compat.Level == "fatal" { // 理论不可达(数量校验不产生 fatal);防御保留
		writeSoftErr(w, "E_THEME_FATAL", "主题致命不兼容,未切换")
		return
	}

	// 立即生效并持久化 theme + theme-compatibility(Q6.3/§5)
	if err := s.withCfg(func(c *config.Config) error {
		c.Theme = tf.Name
		c.ThemeCompatibility = int8(compat.Count)
		return nil
	}); err != nil {
		writeErr(w, http.StatusInternalServerError, "E_INTERNAL", "持久化主题失败: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, ThemeMeta{
		Name:          tf.Name,
		Display:       tf.Display,
		Active:        true,
		Compatibility: compat,
		Vars:          tf.Vars,
	})
}

// compatOf 按 D7 数量校验:requires.api_count 超出现有接口数 → partial(差值);
// api 列表字段保留但不参与校验。解析失败产生的 fatal 由调用方直接构造。
func compatOf(tf themeFile, apiCount int) compatInfo {
	if tf.Requires.APICount > apiCount {
		return compatInfo{Level: "partial", Count: tf.Requires.APICount - apiCount}
	}
	return compatInfo{Level: "ok", Count: 0}
}

func readThemeFile(path string) (themeFile, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return themeFile{}, err
	}
	var tf themeFile
	if err := json.Unmarshal(data, &tf); err != nil {
		return themeFile{}, fmt.Errorf("解析 %s: %w", filepath.Base(path), err)
	}
	if tf.Name == "" {
		return themeFile{}, fmt.Errorf("%s 缺少 name 字段", filepath.Base(path))
	}
	return tf, nil
}
