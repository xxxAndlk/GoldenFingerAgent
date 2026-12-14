package agentsessions

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"goldenfinger/agent/internal/store"
)

// Service 把「扫描到的外部会话」和「本地记住的会话」合在一起。
// 记住的会话文件消失时仍然返回，但 Available=false，避免用户以为记录丢了。
type Service struct {
	Repo       *store.ExternalSessionRepo
	Discoverer *Discoverer
	Workspace  string
	// Tasks 用于区分“已被金手指登记的 Worker”和“Agent 自己的候选会话”。
	Tasks *store.WorkTaskRepo
}

func NewService(repo *store.ExternalSessionRepo, home, appData, workspace string) *Service {
	return &Service{Repo: repo, Discoverer: NewDiscoverer(home, appData), Workspace: workspace}
}

// List 扫描目标 Agent，并把结果写回索引；随后合并历史记忆。
func (s *Service) List(ctx context.Context, ownerID, agentID, workspace string, limit int) ([]Session, error) {
	if s == nil || s.Discoverer == nil {
		return nil, errors.New("session service not configured")
	}
	discovered, discoverErr := s.Discoverer.Discover(agentID, workspace)
	byKey := make(map[string]Session, len(discovered))
	for i := range discovered {
		item := discovered[i]
		if existing, ok := byKey[item.ID]; !ok || item.LastActiveAt.After(existing.LastActiveAt) {
			byKey[item.ID] = item
		}
		if s.Repo != nil && ownerID != "" {
			_ = s.Repo.Upsert(ctx, toStore(ownerID, item))
		}
	}
	var remembered []store.ExternalAgentSession
	if s.Repo != nil && ownerID != "" {
		remembered, _ = s.Repo.List(ctx, ownerID, agentID, workspace, 200)
	}
	for _, row := range remembered {
		key := row.AgentID + ":" + row.SessionID
		if _, ok := byKey[key]; ok {
			continue
		}
		item := fromStore(row)
		item.Available = Available(&item)
		byKey[key] = item
	}
	out := make([]Session, 0, len(byKey))
	for _, item := range byKey {
		if workspace != "" && !samePath(item.Workspace, workspace) {
			continue
		}
		out = append(out, item)
	}
	s.markWorkers(ctx, ownerID, out)
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].LastActiveAt.Equal(out[j].LastActiveAt) {
			return out[i].LastActiveAt.After(out[j].LastActiveAt)
		}
		return out[i].Title > out[j].Title
	})
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	if len(out) > limit {
		out = out[:limit]
	}
	if discoverErr != nil && len(out) == 0 {
		return out, discoverErr
	}
	return out, nil
}

// Get 先查本地记忆，再在仍然存在的文件里刷新；agentID 可为空。
func (s *Service) Get(ctx context.Context, ownerID, agentID, sessionID string) (*Session, error) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil, errors.New("session_id 不能为空")
	}
	if s.Repo != nil && ownerID != "" {
		var row *store.ExternalAgentSession
		var err error
		if agentID != "" {
			row, err = s.Repo.Get(ctx, ownerID, agentID, sessionID)
		} else {
			row, err = s.Repo.FindBySessionID(ctx, ownerID, sessionID)
		}
		if err != nil {
			return nil, err
		}
		if row != nil {
			item := fromStore(*row)
			item.Available = Available(&item)
			if item.Available {
				return &item, nil
			}
			// 文件可能被移动/重建；继续扫描一次，找到就覆盖旧路径。
		}
	}
	if s.Discoverer == nil {
		return nil, errors.New("session not found")
	}
	found, err := s.Discoverer.Discover(agentID, "")
	if err != nil && len(found) == 0 {
		return nil, err
	}
	for i := range found {
		if found[i].SessionID != sessionID {
			continue
		}
		item := found[i]
		if s.Repo != nil && ownerID != "" {
			_ = s.Repo.Upsert(ctx, toStore(ownerID, item))
		}
		return &item, nil
	}
	if s.Repo != nil && ownerID != "" {
		var row *store.ExternalAgentSession
		if agentID != "" {
			row, _ = s.Repo.Get(ctx, ownerID, agentID, sessionID)
		} else {
			row, _ = s.Repo.FindBySessionID(ctx, ownerID, sessionID)
		}
		if row != nil {
			item := fromStore(*row)
			item.Available = false
			return &item, nil
		}
	}
	return nil, fmt.Errorf("未找到会话 %s", sessionID)
}

// Read 返回会话元数据与最近消息。正文只读文件尾。
func (s *Service) Read(ctx context.Context, ownerID, agentID, sessionID string, limit int) (*Session, []Message, error) {
	item, err := s.Get(ctx, ownerID, agentID, sessionID)
	if err != nil {
		return nil, nil, err
	}
	if !Available(item) {
		return item, nil, errors.New("会话文件已不存在，只有本地记忆")
	}
	messages, err := ReadMessages(item.FilePath, item.AgentID, limit)
	if err != nil {
		return item, nil, err
	}
	item.Worker = s.isWorker(ctx, ownerID, item.SessionID)
	if s.Repo != nil && ownerID != "" {
		_ = s.Repo.Upsert(ctx, toStore(ownerID, *item))
	}
	return item, messages, nil
}

// RememberID 把 CLI 输出里的 session_id 写入本地索引。
// 找不到会话文件时也保存最小记录，后续仍能生成 resume 命令。
func (s *Service) RememberID(ctx context.Context, ownerID, agentID, sessionID string) (*Session, error) {
	sessionID = strings.TrimSpace(sessionID)
	agentID = strings.TrimSpace(agentID)
	if s == nil || ownerID == "" || agentID == "" || sessionID == "" {
		return nil, errors.New("remember session: owner/agent/session required")
	}
	if item, err := s.Get(ctx, ownerID, agentID, sessionID); err == nil && item != nil {
		return item, nil
	}
	item := Session{
		ID: agentID + ":" + sessionID, AgentID: agentID, AgentName: agentLabel(agentID),
		Kind: kindFor(agentID), SessionID: sessionID, Title: "已记住的会话",
		ResumeArgs: ResumeArgs(agentID, sessionID), ResumeCommand: ResumeCommand(agentID, sessionID),
		LastActiveAt: time.Now(), Available: false,
	}
	if s.Repo != nil {
		if err := s.Repo.Upsert(ctx, toStore(ownerID, item)); err != nil {
			return nil, err
		}
	}
	return &item, nil
}

func (s *Service) markWorkers(ctx context.Context, ownerID string, items []Session) {
	if s == nil || s.Tasks == nil || ownerID == "" || len(items) == 0 {
		return
	}
	ids, err := s.Tasks.WorkerSessionIDs(ctx, ownerID)
	if err != nil {
		return
	}
	for i := range items {
		items[i].Worker = ids[items[i].SessionID]
	}
}

func (s *Service) isWorker(ctx context.Context, ownerID, sessionID string) bool {
	if s == nil || s.Tasks == nil || ownerID == "" || strings.TrimSpace(sessionID) == "" {
		return false
	}
	ids, err := s.Tasks.WorkerSessionIDs(ctx, ownerID)
	return err == nil && ids[sessionID]
}

func toStore(ownerID string, item Session) *store.ExternalAgentSession {
	args, _ := json.Marshal(item.ResumeArgs)
	return &store.ExternalAgentSession{
		ID: item.ID, OwnerUserID: ownerID, AgentID: item.AgentID, Kind: item.Kind,
		SessionID: item.SessionID, FilePath: item.FilePath, Workspace: item.Workspace,
		Title: item.Title, Preview: item.Preview, ResumeArgs: string(args),
		MessageCount: 0, LastActiveAt: item.LastActiveAt,
		CreatedAt: time.Now(), UpdatedAt: time.Now(),
	}
}

func fromStore(row store.ExternalAgentSession) Session {
	var args []string
	_ = json.Unmarshal([]byte(row.ResumeArgs), &args)
	return Session{
		ID: row.AgentID + ":" + row.SessionID, AgentID: row.AgentID, AgentName: agentLabel(row.AgentID),
		Kind: row.Kind, SessionID: row.SessionID, FilePath: row.FilePath, Workspace: row.Workspace,
		Title: row.Title, Preview: row.Preview, ResumeArgs: args,
		ResumeCommand: ResumeCommand(row.AgentID, row.SessionID),
		LastActiveAt:  row.LastActiveAt, Available: row.FilePath != "" && fileExists(row.FilePath),
	}
}

func agentLabel(agentID string) string {
	switch agentID {
	case AgentOhMyGame:
		return "OhMyGame"
	case AgentClaude:
		return "Claude Code"
	case AgentPi:
		return "Pi"
	case AgentCodex:
		return "Codex"
	default:
		return agentID
	}
}

func kindFor(agentID string) string {
	if agentID == AgentOhMyGame {
		return KindDesktop
	}
	return KindCLI
}

// WorkspaceOf 解析会话所在项目；用于 delegate 未显式给 work_dir 时回退。
func WorkspaceOf(session *Session) string {
	if session == nil {
		return ""
	}
	workspace := strings.TrimSpace(session.Workspace)
	if workspace == "" {
		return ""
	}
	if info, err := os.Stat(workspace); err == nil && info.IsDir() {
		return workspace
	}
	return ""
}
