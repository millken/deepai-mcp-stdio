package mcpbridge

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/millken/deepai/pkg/models"
	"github.com/millken/deepai/pkg/runcode"
	"github.com/millken/deepai/pkg/tools"
	"github.com/millken/deepai/pkg/tools/builtin"
)

type WorkspaceSession struct {
	Workspace   WorkspaceConfig
	ReadTracker *tools.ReadTracker
	ReadOnlyReg *tools.Registry
	FullReg     *tools.Registry
	scrubber    *Scrubber
	maxOutBytes int

	mu       sync.Mutex
	lastUsed time.Time
}

func (s *WorkspaceSession) Touch() {
	s.mu.Lock()
	s.lastUsed = time.Now()
	s.mu.Unlock()
}

type SessionPool struct {
	workspaces  map[string]WorkspaceConfig
	defaultWS   string
	idleTTL     time.Duration
	maxOutBytes int
	scrubber    *Scrubber
	extraTools  func(ws WorkspaceConfig, readOnly bool) []models.Tool

	mu       sync.Mutex
	sessions map[string]*WorkspaceSession
}

type PoolConfig struct {
	Workspaces  map[string]WorkspaceConfig
	DefaultWS   string
	IdleTTL     time.Duration
	MaxOutBytes int
	Scrubber    *Scrubber
	ExtraTools  func(ws WorkspaceConfig, readOnly bool) []models.Tool
}

func NewSessionPool(cfg PoolConfig) *SessionPool {
	wsCopy := make(map[string]WorkspaceConfig, len(cfg.Workspaces))
	for k, ws := range cfg.Workspaces {
		if strings.TrimSpace(ws.Root) != "" {
			if abs, err := filepath.Abs(ws.Root); err == nil {
				if resolved, rerr := filepath.EvalSymlinks(abs); rerr == nil {
					abs = resolved
				}
				ws.Root = abs
			}
		}
		wsCopy[k] = ws
	}
	if cfg.IdleTTL <= 0 {
		cfg.IdleTTL = 30 * time.Minute
	}
	if cfg.MaxOutBytes <= 0 {
		cfg.MaxOutBytes = 50 * 1024
	}
	return &SessionPool{
		workspaces:  wsCopy,
		defaultWS:   cfg.DefaultWS,
		idleTTL:     cfg.IdleTTL,
		maxOutBytes: cfg.MaxOutBytes,
		scrubber:    cfg.Scrubber,
		extraTools:  cfg.ExtraTools,
		sessions:    make(map[string]*WorkspaceSession),
	}
}

func (p *SessionPool) WorkspaceNames() []string {
	names := make([]string, 0, len(p.workspaces))
	for name := range p.workspaces {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

func (p *SessionPool) Acquire(sub, wsName string) (*WorkspaceSession, error) {
	if wsName == "" {
		wsName = p.defaultWS
	}
	ws, ok := p.workspaces[wsName]
	if !ok {
		return nil, fmt.Errorf("unknown workspace %q", wsName)
	}

	key := sub + "\x00" + ws.Name
	p.mu.Lock()
	defer p.mu.Unlock()

	if sess, exists := p.sessions[key]; exists {
		sess.Touch()
		return sess, nil
	}

	sess := &WorkspaceSession{
		Workspace:   ws,
		ReadTracker: tools.NewReadTracker(),
		ReadOnlyReg: p.buildRegistry(ws, true),
		FullReg:     p.buildRegistry(ws, false),
		scrubber:    p.scrubber,
		maxOutBytes: p.maxOutBytes,
		lastUsed:    time.Now(),
	}
	p.sessions[key] = sess
	return sess, nil
}

func (p *SessionPool) buildRegistry(ws WorkspaceConfig, readOnly bool) *tools.Registry {
	reg := tools.NewRegistry()

	for _, t := range []models.Tool{
		builtin.ReadFileTool(),
		builtin.GlobTool(),
		builtin.GrepTool(),
		builtin.CodeMapTool(),
	} {
		_ = reg.Register(wrapToolForWorkspace(t, ws, p.scrubber, p.maxOutBytes))
	}

	if !readOnly && ws.AllowWrite {
		for _, t := range []models.Tool{builtin.WriteFileTool(), builtin.EditFileTool()} {
			_ = reg.Register(wrapToolForWorkspace(t, ws, p.scrubber, p.maxOutBytes))
		}
	}

	if p.extraTools != nil {
		for _, t := range p.extraTools(ws, readOnly) {
			_ = reg.Register(wrapToolForWorkspace(t, ws, p.scrubber, p.maxOutBytes))
		}
	}
	return reg
}

func (p *SessionPool) StartJanitor(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	go func() {
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				cutoff := time.Now().Add(-p.idleTTL)
				p.mu.Lock()
				for k, s := range p.sessions {
					s.mu.Lock()
					expired := s.lastUsed.Before(cutoff)
					s.mu.Unlock()
					if expired {
						delete(p.sessions, k)
					}
				}
				p.mu.Unlock()
			}
		}
	}()
}

func (s *WorkspaceSession) Execute(ctx context.Context, toolName string, args map[string]any, readOnly bool, contextWindow int) (models.ToolResult, error) {
	reg := s.FullReg
	if readOnly {
		reg = s.ReadOnlyReg
	}

	ctx = tools.WithReadTracker(ctx, s.ReadTracker)
	ctx = tools.WithContextWindow(ctx, contextWindow)
	ctx = tools.WithDispatch(ctx, &tools.Dispatch{
		Registry:       reg,
		MaxConcurrency: 8,
	})

	call := models.ToolCall{
		ID:        fmt.Sprintf("mcp_%s_%d", toolName, time.Now().UnixNano()),
		Name:      toolName,
		Arguments: args,
		Status:    models.CallStatusPending,
	}

	var (
		res models.ToolResult
		err error
	)
	if toolName == "run_code" {
		res, err = runcode.RunCodeHandler(ctx, call)
		finalizeToolResult("run_code", &res, s.scrubber, s.maxOutBytes)
	} else {
		res, err = reg.Execute(ctx, call)
	}
	return res, err
}
