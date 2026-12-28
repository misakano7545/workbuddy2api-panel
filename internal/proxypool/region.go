package proxypool

import (
	"errors"
	"fmt"
	"log"
	"math/rand/v2"
	"sort"
	"strings"
	"time"
)

// region.go 按出口地区自动分组与分配。
//
// 地区来自出口画像（intel.go 的 ExitInfo.RegionKey）：国家码 + 省级地区。
// 这里不维护手工池表——同一个地区的节点天然是一组；账号可以按地区自动分配
// 到组内「绑号最少」的节点并固定下来，每个代理的绑号上限由
// settings.max_bindings_per_proxy 控制。改绑（settings.rebind_minutes）默认关闭。

// bindingCounts 每个节点当前绑定的账号数（fixed，含自动分配）。
func bindingCounts(d disk) map[string]int {
	counts := make(map[string]int, len(d.Nodes))
	for _, b := range d.Bindings {
		if b.Mode == "fixed" || b.Mode == "region" {
			counts[b.ProxyID]++
		}
	}
	return counts
}

// pickRegionNodeLocked 在同地区节点里按「绑号最少」挑一个（调用方持 m.mu）。
//
// 优先启用且健康的节点；一条健康节点都没有时仍可从启用且未判不健康的节点里挑
// （刚重启/刚导入还没探测完），但不会把不健康、被停用或已到绑号上限的节点分出去。
func (m *Manager) pickRegionNodeLocked(region string, counts map[string]int, nodes []node) (node, error) {
	region = strings.TrimSpace(region)
	if region == "" {
		return node{}, errors.New("region is required")
	}
	maxPer := m.data.Settings.MaxBindingsPerProxy
	var healthy, usable []node
	total := 0
	for _, n := range nodes {
		if m.exit[n.ID].RegionKey() != region {
			continue
		}
		total++
		if !n.Enabled {
			continue
		}
		if maxPer > 0 && counts[n.ID] >= maxPer {
			continue
		}
		if m.health[n.ID].status == "unhealthy" {
			continue
		}
		usable = append(usable, n)
		if m.health[n.ID].status == "healthy" {
			healthy = append(healthy, n)
		}
	}
	if total == 0 {
		return node{}, fmt.Errorf("no proxy in region %q", region)
	}
	candidates := healthy
	if len(candidates) == 0 {
		candidates = usable
	}
	if len(candidates) == 0 {
		return node{}, fmt.Errorf("region %q has no available proxy (disabled, unhealthy or at the binding limit)", region)
	}
	min := counts[candidates[0].ID]
	for _, n := range candidates[1:] {
		if c := counts[n.ID]; c < min {
			min = c
		}
	}
	tied := make([]node, 0, len(candidates))
	for _, n := range candidates {
		if counts[n.ID] == min {
			tied = append(tied, n)
		}
	}
	return tied[rand.IntN(len(tied))], nil
}

// BindAutoByRegion 给账号绑定一个地区代理组，并选一条当前节点。
// 绑定记为 region + region + proxy_id + auto=true：之后节点不健康时只在同地区
// 换节点，不会跨地区；ProxyID 只是当前节点，地区本身才是绑定的约束。
func (m *Manager) BindAutoByRegion(uid, region string) (string, error) {
	if strings.TrimSpace(uid) == "" {
		return "", errors.New("uid is required")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return "", &Error{Reason: "pool closed"}
	}
	d := m.copyLocked()
	counts := bindingCounts(d)
	// 该账号原来就固定绑在某条代理上时，选新绑定不应把「自己的旧绑定」算成占用，
	// 否则上限=1 时把账号重新按地区分配到同一条代理都会被误判为已满。
	if old, ok := d.Bindings[uid]; ok && (old.Mode == "fixed" || old.Mode == "region") && counts[old.ProxyID] > 0 {
		counts[old.ProxyID]--
	}
	n, err := m.pickRegionNodeLocked(region, counts, d.Nodes)
	if err != nil {
		return "", err
	}
	d.Bindings[uid] = Binding{Mode: "region", Region: region, ProxyID: n.ID, Auto: true}
	if err := m.commitLocked(d); err != nil {
		return "", err
	}
	return n.ID, nil
}

// BindAutoProxy 把已经选定的节点写成 fixed + auto=true 的绑定（登录流程里
// pickLoginRoute/PickForLoginRegion 已选好节点，这里只负责落绑定）。
func (m *Manager) BindAutoProxy(uid, proxyID string) error {
	if strings.TrimSpace(uid) == "" || strings.TrimSpace(proxyID) == "" {
		return errors.New("uid and proxy_id are required")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return &Error{Reason: "pool closed"}
	}
	b := Binding{Mode: "fixed", ProxyID: proxyID, Auto: true}
	if err := m.validateBindingLocked(b); err != nil {
		return err
	}
	d := m.copyLocked()
	d.Bindings[uid] = b
	return m.commitLocked(d)
}

// BindAutoRegionProxy 把登录时选定的地区节点写成持久化的 region 绑定。
// region 是用户选择的地区键，proxyID 是这次登录实际用的节点；之后节点不健康
// 时只在本地区内换节点。
func (m *Manager) BindAutoRegionProxy(uid, region, proxyID string) error {
	if strings.TrimSpace(uid) == "" || strings.TrimSpace(region) == "" || strings.TrimSpace(proxyID) == "" {
		return errors.New("uid, region and proxy_id are required")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return &Error{Reason: "pool closed"}
	}
	b := Binding{Mode: "region", Region: region, ProxyID: proxyID, Auto: true}
	if err := m.validateBindingLocked(b); err != nil {
		return err
	}
	d := m.copyLocked()
	d.Bindings[uid] = b
	return m.commitLocked(d)
}

// PickForLoginRegion 为加号按地区挑一条出口（尚未绑定，登录成功后由调用方绑成 auto）。
func (m *Manager) PickForLoginRegion(region string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return "", &Error{Reason: "pool closed"}
	}
	d := m.copyLocked()
	n, err := m.pickRegionNodeLocked(region, bindingCounts(d), d.Nodes)
	if err != nil {
		return "", err
	}
	return n.ID, nil
}

// rebindLocked 把不可用节点上的自动绑定挪到同地区绑号最少的可用代理。
//
//   - region 模式：节点被判不健康（连续失败达到 failure_threshold）后立即在本地区
//     换节点；同地区没有可用节点就保持原绑定，绝不跨地区。
//   - 旧式 fixed+auto：仍按 settings.rebind_minutes 的连续不可用时间改绑；0 = 关闭。
//   - 手工固定绑定不动。
//
// 调用方持 m.mu。
func (m *Manager) rebindLocked(now time.Time) {
	minutes := m.data.Settings.RebindMinutes
	after := time.Duration(minutes) * time.Minute
	d := m.copyLocked()
	counts := bindingCounts(d)
	changed := false
	for _, n := range d.Nodes {
		h := m.health[n.ID]
		if h.status != "unhealthy" {
			continue
		}
		var uids []string
		for uid, b := range d.Bindings {
			if b.ProxyID != n.ID {
				continue
			}
			switch {
			case b.Mode == "region":
				uids = append(uids, uid)
			case b.Mode == "fixed" && b.Auto:
				if minutes > 0 && !h.downSince.IsZero() && now.Sub(h.downSince) >= after {
					uids = append(uids, uid)
				}
			}
		}
		sort.Strings(uids)
		for _, uid := range uids {
			b := d.Bindings[uid]
			region := b.Region
			if region == "" && b.Mode == "fixed" {
				region = m.exit[n.ID].RegionKey()
			}
			if region == "" {
				continue
			}
			// 当前账号还挂在 n 上；先把它从 n 的占用里扣掉，避免把自己算成
			// 已满而无法换到同地区的空闲节点。
			if counts[n.ID] > 0 {
				counts[n.ID]--
			}
			repl, err := m.pickRegionNodeLocked(region, counts, d.Nodes)
			if err != nil {
				counts[n.ID]++
				continue
			}
			b.ProxyID = repl.ID
			d.Bindings[uid] = b
			counts[repl.ID]++
			changed = true
			log.Printf("[proxypool] 节点 %s 不可用，账号 %s 在同地区 %s 改绑 %s → %s",
				n.Name, uid, region, n.Name, repl.Name)
		}
	}
	if changed {
		if err := m.commitLocked(d); err != nil {
			log.Printf("[proxypool] 自动改绑落盘失败: %v", err)
		}
	}
}
