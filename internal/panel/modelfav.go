// modelfav.go 模型「收藏置顶」名单（data/model-favorites.json）。
//
// 纯面板展示排序（收藏的模型排到列表最前面），网关 /v1/models 不读它——放数据目录
// 的小文件而不是 config.json，是为了不把「个人 UI 偏好」混进网关行为配置。
// 文件缺失/损坏按空名单处理；写盘失败只记日志，收藏动作在内存里仍然生效到重启。
package panel

import (
	"encoding/json"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// ModelFavStore 收藏名单（按收藏顺序保存）。
type ModelFavStore struct {
	mu     sync.Mutex
	path   string
	list   []string
	set    map[string]bool
	loaded bool
}

func NewModelFavStore(path string) *ModelFavStore {
	return &ModelFavStore{path: path, set: map[string]bool{}}
}

func (s *ModelFavStore) loadLocked() {
	if s.loaded {
		return
	}
	s.loaded = true
	if s.path == "" {
		return
	}
	raw, err := os.ReadFile(s.path)
	if err != nil {
		return
	}
	var f struct {
		Favorites []string `json:"favorites"`
	}
	if json.Unmarshal(raw, &f) != nil {
		return
	}
	for _, id := range f.Favorites {
		id = strings.TrimSpace(id)
		if id == "" || s.set[id] {
			continue
		}
		s.list = append(s.list, id)
		s.set[id] = true
	}
}

// Snapshot 收藏名单（按收藏顺序，去重）。nil store 返回空集。
func (s *ModelFavStore) Snapshot() []string {
	if s == nil {
		return []string{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadLocked()
	out := make([]string, len(s.list))
	copy(out, s.list)
	return out
}

// Set 收藏/取消收藏并落盘，返回操作后的名单长度。
func (s *ModelFavStore) Set(id string, fav bool) int {
	if s == nil {
		return 0
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadLocked()
	if fav {
		if !s.set[id] {
			s.set[id] = true
			s.list = append(s.list, id)
		}
	} else if s.set[id] {
		delete(s.set, id)
		out := s.list[:0]
		for _, it := range s.list {
			if it != id {
				out = append(out, it)
			}
		}
		s.list = out
	}
	s.saveLocked()
	return len(s.list)
}

func (s *ModelFavStore) saveLocked() {
	if s.path == "" {
		return
	}
	raw, err := json.MarshalIndent(map[string]any{"favorites": s.list}, "", "  ")
	if err != nil {
		return
	}
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		log.Printf("WARN: [modelfav] mkdir %s: %v", dir, err)
		return
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		log.Printf("WARN: [modelfav] write %s: %v", tmp, err)
		return
	}
	if err := os.Rename(tmp, s.path); err != nil {
		log.Printf("WARN: [modelfav] rename %s: %v", s.path, err)
	}
}

// modelFavorites GET /panel/api/model_favorites 返回收藏名单（收藏顺序）。
func (p *Panel) modelFavorites(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"favorites": p.cfg.ModelFavs.Snapshot()})
}

// setModelFavorite POST /panel/api/model_favorite {"id":"cn:xxx","fav":true}
// 仅改面板展示排序（收藏置顶），不写 config.json、不影响 /v1/models。
func (p *Panel) setModelFavorite(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID  string `json:"id"`
		Fav bool   `json:"fav"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "parse body: "+err.Error())
		return
	}
	id := strings.TrimSpace(req.ID)
	realm, bare, ok := strings.Cut(id, ":")
	if !ok || bare == "" || (realm != "cn" && realm != "global") {
		writeErr(w, http.StatusBadRequest, "id 需为 cn:模型名 或 global:模型名")
		return
	}
	n := p.cfg.ModelFavs.Set(id, req.Fav)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "id": id, "fav": req.Fav, "count": n})
}
