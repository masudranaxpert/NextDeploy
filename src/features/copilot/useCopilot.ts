import { useState, useEffect, useRef, useCallback } from 'react';
import { requestJson, type ApiResult } from '../../lib/api/http';
import type {
  CopilotMessage,
  CopilotStatus,
  ToolExecution,
  AIModel,
  ProvidersConfig,
  LoginProvider,
  OAuthPrompt,
  ThinkingLevel,
  ChatSession,
  AutonomyMode,
  SlashCommand,
  WorkDir,
  EngineSettings,
  UiPrompt,
  FormPrompt,
  AgentTodo,
  Subagent,
  AskPrompt,
  SessionStats,
  QueueState,
  RestoredQueuedMessage,
  LiveTurnSnapshot,
} from './types';

interface ServerSession {
  scope: string;
  path: string;
  id: string;
  title: string;
  updatedAt: number;
  current: boolean;
}

const EMPTY_QUEUE: QueueState = { steering: [], followUp: [], liveSteered: 0 };
const BUSY_MODE_STORAGE_KEY = 'nd_copilot_busy_mode';

function readStoredBusyMode(): 'steer' | 'followUp' {
  try {
    return typeof localStorage !== 'undefined' && localStorage.getItem(BUSY_MODE_STORAGE_KEY) === 'followUp'
      ? 'followUp'
      : 'steer';
  } catch {
    return 'steer';
  }
}

function normalizeQueue(raw?: Partial<QueueState> | null): QueueState {
  if (!raw) return EMPTY_QUEUE;
  return {
    steering: Array.isArray(raw.steering) ? raw.steering : [],
    followUp: Array.isArray(raw.followUp) ? raw.followUp : [],
    liveSteered: typeof raw.liveSteered === 'number' ? raw.liveSteered : 0,
  };
}

function mapServerMessages(list: Array<Record<string, any>>): CopilotMessage[] {
  return (list || []).map((m) => ({
    id: m.id,
    role: m.role,
    kind: m.kind,
    attached: m.attached,
    images: m.images,
    content: m.content || '',
    thinking: m.thinking || undefined,
    timestamp: m.timestamp || Date.now(),
    toolCalls: (m.toolCalls || []).map((t: any) => ({
      id: t.id,
      name: t.name,
      args: t.args,
      intent: t.intent || undefined,
      result: t.details
        ? { content: [{ type: 'text', text: t.result || '' }], details: t.details }
        : t.result,
      status:
        t.status === 'failed'
          ? 'failed'
          : t.status === 'running'
            ? 'running'
            : 'completed',
      startedAt: m.timestamp || Date.now(),
      endedAt: t.status === 'running' ? undefined : m.timestamp || Date.now(),
    })),
  })) as CopilotMessage[];
}

export function formatCopilotError(raw: string): { text: string; isQuota: boolean } {
  const trimmed = (raw || '').trim();
  const isQuota = /429|resource_exhausted|quota|rate[_\s-]*limit|too many requests|cooldown|credential.*blocked/i.test(
    trimmed
  );
  if (!trimmed) {
    return { text: 'Engine error', isQuota: false };
  }
  if (!isQuota) {
    return { text: trimmed, isQuota: false };
  }

  let detail = '';
  const jsonStart = trimmed.indexOf('{');
  if (jsonStart >= 0) {
    try {
      const parsed = JSON.parse(trimmed.slice(jsonStart)) as {
        error?: { message?: string };
        message?: string;
      };
      detail = (parsed.error?.message || parsed.message || '').trim();
    } catch {
      // keep fallback below
    }
  }
  const summary = detail || 'Upstream capacity or quota exhausted.';
  return {
    text: `Rate limit / quota reached (429): ${summary} Try switching models below or adding another account in AI Settings.`,
    isQuota: true,
  };
}

export function useCopilot() {
  // Conversations live in omp itself (session files in the persistent volume);
  // the UI only mirrors them.
  const [sessions, setSessions] = useState<ChatSession[]>([]);
  const [activeSessionId, setActiveSessionId] = useState<string>('');
  const [viewingSessionId, setViewingSessionId] = useState<string>('');
  const [messages, setMessages] = useState<CopilotMessage[]>([]);

  // Models, Thinking, Context & Providers
  const [models, setModels] = useState<AIModel[]>([]);
  const [activeModelId, setActiveModelId] = useState<string>('');
  const [thinkingLevel, setThinkingLevelState] = useState<ThinkingLevel>('low');
  const [availableThinkingLevels, setAvailableThinkingLevels] = useState<string[]>([]);
  const [contextUsage, setContextUsage] = useState<{
    tokens: number;
    contextWindow: number;
    percent: number;
  } | null>(null);
  const [slashCommands, setSlashCommands] = useState<SlashCommand[]>([]);
  const [providers, setProviders] = useState<ProvidersConfig | null>(null);
  const [loginProviders, setLoginProviders] = useState<LoginProvider[]>([]);
  const [oauthPrompt, setOauthPrompt] = useState<OAuthPrompt | null>(null);
  const [oauthError, setOauthError] = useState<string | null>(null);
  const [workDir, setWorkDirState] = useState<WorkDir | null>(null);
  const [engineSettings, setEngineSettings] = useState<EngineSettings>({
    fastMode: false,
    autoCompaction: true,
    autoRetry: true,
    busyMode: readStoredBusyMode(),
  });
  const [notice, setNotice] = useState<{ level: string; text: string; isQuota?: boolean } | null>(null);
  const [uiPrompt, setUiPrompt] = useState<UiPrompt | null>(null);
  const [formPrompt, setFormPrompt] = useState<FormPrompt | null>(null);
  const [todos, setTodos] = useState<AgentTodo[]>([]);
  const [subagents, setSubagents] = useState<Subagent[]>([]);
  const [stats, setStats] = useState<SessionStats | null>(null);
  const [askPrompt, setAskPrompt] = useState<AskPrompt | null>(null);
  const [queue, setQueue] = useState<QueueState>(EMPTY_QUEUE);
  const [busyMode, setBusyModeState] = useState<'steer' | 'followUp'>(readStoredBusyMode);
  const [turnStartedAt, setTurnStartedAt] = useState<number | null>(null);

  const activeModel = models.find((m) => m.id === activeModelId) || models[0] || null;

  // Status
  const [status, setStatus] = useState<CopilotStatus>({
    running: false,
    active: false,
    autonomyMode: 'write',
  });
  const [isProcessing, setIsProcessing] = useState(false);
  const [connectionError, setConnectionError] = useState<string | null>(null);

  const activeMessageIdRef = useRef<string | null>(null);
  const lastAssistantMsgIdRef = useRef<string | null>(null);
  const silentCommandRef = useRef(false); // next slash-command output is a notice, not a chat message
  const thinkingStartRef = useRef<number | null>(null);
  const activeSessionIdRef = useRef<string>('');
  const viewingSessionIdRef = useRef<string>('');
  const isProcessingRef = useRef<boolean>(false);
  const hasOpenedOnceRef = useRef<boolean>(false);

  const syncActiveSession = useCallback((path: string, alsoView = false) => {
    if (!path) return;
    const prevActive = activeSessionIdRef.current;
    activeSessionIdRef.current = path;
    setActiveSessionId(path);
    if (alsoView || !viewingSessionIdRef.current || viewingSessionIdRef.current === prevActive) {
      viewingSessionIdRef.current = path;
      setViewingSessionId(path);
    }
  }, []);

  const syncProcessing = useCallback((next: boolean) => {
    isProcessingRef.current = next;
    setIsProcessing(next);
  }, []);

  const isViewingOtherWhileBusy =
    isProcessing &&
    Boolean(viewingSessionId) &&
    Boolean(activeSessionId) &&
    viewingSessionId !== activeSessionId;

  const isViewingActive = useCallback(() => {
    return (
      !viewingSessionIdRef.current ||
      !activeSessionIdRef.current ||
      viewingSessionIdRef.current === activeSessionIdRef.current
    );
  }, []);

  const refreshSessions = useCallback(async () => {
    const res = await requestJson<{ sessions: ServerSession[] }>('/api/v1/copilot/sessions');
    if (!res.ok || !res.data) return;
    const list = res.data.sessions || [];
    setSessions(
      list.map((x) => ({
        id: x.path,
        group: x.scope,
        title: x.title,
        createdAt: x.updatedAt,
        updatedAt: x.updatedAt,
        messageCount: 0,
      }))
    );
    const cur = list.find((x) => x.current)?.path || '';
    if (cur) syncActiveSession(cur, false);
  }, [syncActiveSession]);

  const loadHistory = useCallback(async () => {
    const res = await requestJson<{
      messages: Array<Record<string, any>>;
      active?: boolean;
      activeSessionPath?: string;
      liveTurn?: LiveTurnSnapshot;
    }>('/api/v1/copilot/history');
    if (!res.ok || !res.data) return;

    if (res.data.activeSessionPath) {
      syncActiveSession(res.data.activeSessionPath, false);
    }

    const snap = res.data.liveTurn;
    if (snap) {
      setQueue(normalizeQueue(snap.queue));
      if (snap.pendingInput) setUiPrompt(snap.pendingInput);
      if (snap.pendingAsk) setAskPrompt(snap.pendingAsk);
      if (snap.pendingForm) setFormPrompt(snap.pendingForm);
    }

    const turnActive = Boolean(res.data.active ?? snap?.active);
    if (turnActive) {
      syncProcessing(true);
      setTurnStartedAt((prev) => prev || snap?.startedAt || Date.now());
    }

    if (!isViewingActive()) return;

    const mapped = mapServerMessages(res.data.messages || []);
    if (turnActive) {
      for (let i = mapped.length - 1; i >= 0; i--) {
        if (mapped[i].role === 'assistant') {
          mapped[i] = {
            ...mapped[i],
            isStreaming: true,
            approval: snap?.pendingApproval || mapped[i].approval,
          };
          activeMessageIdRef.current = mapped[i].id;
          lastAssistantMsgIdRef.current = mapped[i].id;
          break;
        }
      }
    } else {
      activeMessageIdRef.current = null;
      setTurnStartedAt(null);
      syncProcessing(false);
    }
    setMessages(mapped);
  }, [isViewingActive, syncActiveSession, syncProcessing]);

  const resetView = useCallback(async () => {
    setTodos([]);
    setSubagents([]);
    setQueue(EMPTY_QUEUE);
    setAskPrompt(null);
    setUiPrompt(null);
    setFormPrompt(null);
    setTurnStartedAt(null);
    activeMessageIdRef.current = null;
    thinkingStartRef.current = null;
    syncProcessing(false);
    await Promise.all([loadHistory(), refreshSessions()]);
  }, [loadHistory, refreshSessions, syncProcessing]);

  const switchSession = useCallback(
    async (path: string) => {
      if (!path) return;
      if (path === activeSessionIdRef.current) {
        viewingSessionIdRef.current = path;
        setViewingSessionId(path);
        await loadHistory();
        return;
      }

      if (isProcessingRef.current) {
        viewingSessionIdRef.current = path;
        setViewingSessionId(path);
        const res = await requestJson<{ path: string; messages: Array<Record<string, any>> }>(
          `/api/v1/copilot/sessions/history?path=${encodeURIComponent(path)}`
        );
        if (!res.ok || !res.data) {
          setNotice({ level: 'error', text: res.error || 'Could not preview conversation' });
          return;
        }
        setMessages(mapServerMessages(res.data.messages || []));
        return;
      }

      const res = await requestJson('/api/v1/copilot/sessions/open', {
        method: 'POST',
        body: JSON.stringify({ path }),
      });
      if (!res.ok) {
        setNotice({ level: 'error', text: res.error || 'Could not open conversation' });
        return;
      }
      syncActiveSession(path, true);
      await resetView();
    },
    [loadHistory, resetView, syncActiveSession]
  );

  const jumpToRunningSession = useCallback(async () => {
    const runningPath = activeSessionIdRef.current;
    if (!runningPath) return;
    viewingSessionIdRef.current = runningPath;
    setViewingSessionId(runningPath);
    await loadHistory();
  }, [loadHistory]);

  const createNewChat = useCallback(async () => {
    if (isProcessingRef.current) {
      setNotice({ level: 'warning', text: 'Stop the current turn before starting a new conversation.' });
      return;
    }
    const res = await requestJson('/api/v1/copilot/session/new', { method: 'POST' });
    if (!res.ok) {
      setNotice({ level: 'error', text: res.error || 'Could not start a new conversation' });
      return;
    }
    activeSessionIdRef.current = '';
    viewingSessionIdRef.current = '';
    setActiveSessionId('');
    setViewingSessionId('');
    await resetView();
  }, [resetView]);

  const deleteSession = useCallback(
    async (path: string) => {
      const res = await requestJson('/api/v1/copilot/sessions', {
        method: 'DELETE',
        body: JSON.stringify({ path }),
      });
      if (!res.ok) {
        setNotice({ level: 'error', text: res.error || 'Could not delete conversation' });
        return;
      }
      if (path === activeSessionIdRef.current || path === viewingSessionIdRef.current) {
        await resetView();
      } else {
        await refreshSessions();
      }
    },
    [refreshSessions, resetView]
  );

  // Fetch status, models, commands, workdir, settings, and providers in parallel
  const refreshEngine = useCallback(async () => {
    const [statusRes, modelsRes, cmdRes, wdRes, setRes, provRes] = await Promise.all([
      requestJson<CopilotStatus>('/api/v1/copilot/status'),
      requestJson<{
        active: string;
        thinkingLevel?: ThinkingLevel;
        availableThinkingLevels?: string[];
        contextUsage?: { tokens: number; contextWindow: number; percent: number };
        models: AIModel[];
      }>('/api/v1/copilot/models'),
      requestJson<{ commands: SlashCommand[] }>('/api/v1/copilot/commands'),
      requestJson<WorkDir>('/api/v1/copilot/workdir'),
      requestJson<EngineSettings>('/api/v1/copilot/settings'),
      requestJson<ProvidersConfig>('/api/v1/copilot/providers'),
    ]);

    if (statusRes.ok && statusRes.data) {
      setStatus(statusRes.data);
      setConnectionError(null);
      syncProcessing(Boolean(statusRes.data.active));
      if (statusRes.data.activeSessionPath) {
        syncActiveSession(statusRes.data.activeSessionPath, false);
      }
      if (statusRes.data.queue) {
        setQueue(normalizeQueue(statusRes.data.queue));
      }
      if (statusRes.data.needsLogin) {
        setNotice((prev) =>
          prev || {
            level: 'warning',
            text: 'No model provider is signed in yet. Open Provider Settings to log in or add an API key.',
          }
        );
      }
    } else {
      setConnectionError(statusRes.error || 'Engine offline');
    }

    if (modelsRes.ok && modelsRes.data) {
      if (modelsRes.data.models) setModels(modelsRes.data.models);
      if (modelsRes.data.active) setActiveModelId(modelsRes.data.active);
      if (modelsRes.data.availableThinkingLevels) {
        setAvailableThinkingLevels(modelsRes.data.availableThinkingLevels);
      }
      if (modelsRes.data.thinkingLevel) setThinkingLevelState(modelsRes.data.thinkingLevel);
      if (modelsRes.data.contextUsage) setContextUsage(modelsRes.data.contextUsage);
    }

    if (cmdRes.ok && cmdRes.data?.commands) setSlashCommands(cmdRes.data.commands);
    if (wdRes.ok && wdRes.data) setWorkDirState(wdRes.data);
    if (setRes.ok && setRes.data) {
      setEngineSettings(setRes.data);
      if (setRes.data.busyMode === 'steer' || setRes.data.busyMode === 'followUp') {
        setBusyModeState(setRes.data.busyMode);
        try {
          localStorage.setItem(BUSY_MODE_STORAGE_KEY, setRes.data.busyMode);
        } catch {}
      }
    }

    if (provRes.ok && provRes.data) {
      setProviders(provRes.data);
      if (provRes.data.loginProviders) {
        setLoginProviders(provRes.data.loginProviders);
      }
    }
  }, [syncActiveSession, syncProcessing]);

  // Select Model
  const selectModel = useCallback(
    async (provider: string, modelId: string) => {
      const prevModelId = activeModelId;
      setActiveModelId(modelId);
      const res = await requestJson<{
        ok: boolean;
        availableThinkingLevels?: string[];
      }>('/api/v1/copilot/models', {
        method: 'POST',
        body: JSON.stringify({ provider, modelId }),
      });
      if (!res.ok) {
        setActiveModelId(prevModelId);
        setNotice({ level: 'error', text: res.error || 'Could not switch model' });
        return;
      }
      if (res.data?.availableThinkingLevels) {
        setAvailableThinkingLevels(res.data.availableThinkingLevels);
      }
      await refreshEngine();
    },
    [activeModelId, refreshEngine]
  );

  // Set Thinking Level
  const setThinkingLevel = useCallback(
    async (level: ThinkingLevel) => {
      const prevLevel = thinkingLevel;
      setThinkingLevelState(level);
      const res = await requestJson('/api/v1/copilot/thinking', {
        method: 'POST',
        body: JSON.stringify({ level }),
      });
      if (!res.ok) {
        setThinkingLevelState(prevLevel);
        setNotice({ level: 'error', text: res.error || 'Could not update thinking effort' });
        return;
      }
      await refreshEngine();
    },
    [refreshEngine, thinkingLevel]
  );

  // Start OAuth Login for provider
  const startOAuthLogin = useCallback(async (providerId: string) => {
    setOauthError(null);
    const res = await requestJson('/api/v1/copilot/login', {
      method: 'POST',
      body: JSON.stringify({ providerId }),
    });
    if (!res.ok) {
      setOauthError(res.error || 'Could not start sign-in');
    }
  }, []);

  // Submit OAuth prompt/code
  const submitOAuthInput = useCallback(
    async (id: string, value: string) => {
      const res = await requestJson('/api/v1/copilot/input', {
        method: 'POST',
        body: JSON.stringify({ id, value }),
      });
      if (res.ok) {
        setOauthPrompt((prev) => (prev ? { id: '', instructions: 'Continuing sign-in…' } : null));
        await refreshEngine();
      }
      return !!res.ok;
    },
    [refreshEngine]
  );

  // Save Providers (BYOK custom keys)
  const saveProviders = useCallback(
    async (keys: Record<string, string>) => {
      const payload: Record<string, string> = {};
      for (const [k, v] of Object.entries(keys)) {
        if (typeof v === 'string') payload[k] = v.trim();
      }
      if (Object.keys(payload).length === 0) return true;
      const res = await requestJson('/api/v1/copilot/providers', {
        method: 'POST',
        body: JSON.stringify(payload),
      });
      if (res.ok) {
        await refreshEngine();
      } else {
        setNotice({ level: 'error', text: res.error || 'Could not save provider settings' });
      }
      return !!res.ok;
    },
    [refreshEngine]
  );

  // SSE event streaming
  useEffect(() => {
    void refreshEngine();
    void loadHistory();
    void refreshSessions();
    void requestJson<{ subagents: Subagent[] }>('/api/v1/copilot/subagents').then((r) => {
      if (r.ok && r.data?.subagents) {
        setSubagents(
          r.data.subagents.map((s) => {
            const running = s.status === 'started' || s.status === 'running';
            const startedAt =
              typeof s.startedAt === 'number' && Number.isFinite(s.startedAt)
                ? s.startedAt
                : typeof s.lastUpdate === 'number' && Number.isFinite(s.lastUpdate)
                  ? s.lastUpdate
                  : Date.now();
            return {
              ...s,
              startedAt,
              endedAt: running ? undefined : s.endedAt || s.lastUpdate || startedAt,
            };
          })
        );
      }
    });

    const eventSource = new EventSource('/api/v1/copilot/stream');

    const updateActiveAssistant = (updater: (msg: CopilotMessage) => CopilotMessage) => {
      syncProcessing(true);
      setTurnStartedAt((prev) => prev || Date.now());
      if (!isViewingActive()) return;
      setMessages((prev) => {
        const targetId = activeMessageIdRef.current;
        if (targetId) {
          const idx = prev.findIndex((m) => m.id === targetId);
          if (idx >= 0) {
            const copy = [...prev];
            copy[idx] = updater(copy[idx]);
            return copy;
          }
        }
        const last = prev[prev.length - 1];
        if (last && last.role === 'assistant' && last.isStreaming) {
          activeMessageIdRef.current = last.id;
          lastAssistantMsgIdRef.current = last.id;
          const copy = [...prev];
          copy[copy.length - 1] = updater(last);
          return copy;
        }
        const nextId = targetId || `a_${Date.now()}_${Math.random().toString(36).slice(2, 6)}`;
        activeMessageIdRef.current = nextId;
        lastAssistantMsgIdRef.current = nextId;
        return [
          ...prev,
          updater({
            id: nextId,
            role: 'assistant',
            content: '',
            timestamp: Date.now(),
            isStreaming: true,
          }),
        ];
      });
    };

    eventSource.onopen = () => {
      if (hasOpenedOnceRef.current) {
        void refreshEngine();
        void refreshSessions();
      }
      hasOpenedOnceRef.current = true;
    };

    eventSource.onmessage = (event) => {
      try {
        if (!event.data || event.data.trim() === ': heartbeat') return;
        const ev = JSON.parse(event.data);

        switch (ev.type) {
          case 'snapshot': {
            const snap = (ev.data || {}) as LiveTurnSnapshot;
            if (snap.sessionPath) syncActiveSession(snap.sessionPath, false);
            setQueue(normalizeQueue(snap.queue));
            setUiPrompt(snap.pendingInput || null);
            setAskPrompt(snap.pendingAsk || null);
            setFormPrompt(snap.pendingForm || null);

            if (snap.active) {
              syncProcessing(true);
              setTurnStartedAt((prev) => prev || snap.startedAt || Date.now());
              if (isViewingActive()) {
                void loadHistory();
              }
            } else {
              syncProcessing(false);
              setTurnStartedAt(null);
              activeMessageIdRef.current = null;
              if (isViewingActive()) {
                setMessages((prev) =>
                  prev.some((m) => m.isStreaming)
                    ? prev.map((m) => (m.isStreaming ? { ...m, isStreaming: false } : m))
                    : prev
                );
              }
            }
            break;
          }

          case 'queue_update': {
            setQueue(normalizeQueue(ev.data));
            break;
          }

          case 'user_message': {
            if (!isViewingActive()) break;
            thinkingStartRef.current = null;
            activeMessageIdRef.current = null;
            const userText = String(ev.delta || '');
            const ts = ev.data?.timestamp || ev.timestamp || Date.now();
            setMessages((prev) => {
              const cleaned = prev.map((m) => (m.isStreaming ? { ...m, isStreaming: false } : m));
              const last = cleaned[cleaned.length - 1];
              if (last && last.role === 'user' && last.content.trim() === userText.trim()) {
                return cleaned;
              }
              return [
                ...cleaned,
                {
                  id: ev.messageId || `u_${Date.now()}_${Math.random().toString(36).slice(2, 6)}`,
                  role: 'user',
                  content: userText,
                  images: ev.data?.images,
                  timestamp: ts,
                },
              ];
            });
            break;
          }

          case 'assistant_start': {
            syncProcessing(true);
            setTurnStartedAt((prev) => prev || Date.now());
            if (!isViewingActive()) break;
            thinkingStartRef.current = null;
            const targetId =
              ev.messageId || `a_${Date.now()}_${Math.random().toString(36).slice(2, 6)}`;
            activeMessageIdRef.current = targetId;
            lastAssistantMsgIdRef.current = targetId;
            setMessages((prev) => {
              const last = prev[prev.length - 1];
              if (last && last.role === 'assistant') {
                if (last.isStreaming) {
                  activeMessageIdRef.current = last.id;
                  lastAssistantMsgIdRef.current = last.id;
                  return prev;
                }
              }
              return [
                ...prev,
                {
                  id: targetId,
                  role: 'assistant',
                  content: '',
                  timestamp: ev.timestamp || Date.now(),
                  isStreaming: true,
                },
              ];
            });
            break;
          }

          case 'text_delta': {
            const delta = ev.delta || '';
            thinkingStartRef.current = null;
            updateActiveAssistant((msg) => ({
              ...msg,
              content: (msg.content || '') + delta,
              isStreaming: true,
            }));
            break;
          }

          case 'thinking_delta': {
            const delta = ev.delta || '';
            if (!thinkingStartRef.current) {
              thinkingStartRef.current = Date.now();
            }
            const durationSec = Math.max(
              1,
              Math.round((Date.now() - thinkingStartRef.current) / 1000)
            );
            updateActiveAssistant((msg) => ({
              ...msg,
              thinking: (msg.thinking || '') + delta,
              thinkingDurationSec: durationSec,
              isStreaming: true,
            }));
            break;
          }

          case 'tool_start': {
            if (!ev.toolName) break;
            thinkingStartRef.current = null;

            let parsedArgs: Record<string, unknown> | undefined;
            try {
              parsedArgs = ev.toolArgs ? JSON.parse(ev.toolArgs) : undefined;
            } catch {
              parsedArgs = undefined;
            }
            const newTool: ToolExecution = {
              id: ev.toolCallId || `tool_${Date.now()}_${Math.random().toString(36).slice(2, 6)}`,
              name: ev.toolName,
              args: parsedArgs,
              intent: ev.intent || undefined,
              status: 'running',
              startedAt: Date.now(),
            };

            updateActiveAssistant((msg) => ({
              ...msg,
              isStreaming: true,
              toolCalls: [...(msg.toolCalls || []), newTool],
            }));
            break;
          }

          case 'tool_update': {
            if (!ev.toolCallId) break;
            updateActiveAssistant((msg) => ({
              ...msg,
              toolCalls: (msg.toolCalls || []).map((t) =>
                t.id === ev.toolCallId ? { ...t, result: ev.result } : t
              ),
            }));
            break;
          }

          case 'tool_end': {
            if (!ev.toolName) break;
            updateActiveAssistant((msg) => ({
              ...msg,
              toolCalls: (msg.toolCalls || []).map((t) => {
                const same = ev.toolCallId
                  ? t.id === ev.toolCallId
                  : t.name === ev.toolName && t.status === 'running';
                return same
                  ? {
                      ...t,
                      name: ev.toolName || t.name,
                      status: ev.isError ? ('failed' as const) : ('completed' as const),
                      result: ev.result,
                      endedAt: Date.now(),
                    }
                  : t;
              }),
            }));
            break;
          }

          case 'approval_required': {
            if (!ev.approval) break;
            updateActiveAssistant((msg) => ({
              ...msg,
              approval: ev.approval,
            }));
            break;
          }

          case 'oauth_open_url': {
            const launchUrl = typeof ev.data?.launchUrl === 'string' ? ev.data.launchUrl : undefined;
            const targetUrl = ev.url || launchUrl;
            setOauthError(null);
            setOauthPrompt((prev) => ({
              id: ev.token || prev?.id || 'oauth',
              url: ev.url,
              launchUrl,
              instructions: ev.instructions,
            }));
            if (targetUrl) {
              window.open(targetUrl, '_blank', 'noopener,noreferrer');
            }
            break;
          }

          case 'oauth_input_required': {
            setOauthPrompt((prev) => ({
              ...(prev || { id: ev.token }),
              id: ev.token,
              title: ev.delta,
              placeholder: ev.placeholder,
              secret: !!ev.data?.secret,
            }));
            break;
          }

          case 'ready':
          case 'commands_update': {
            void refreshEngine();
            break;
          }

          case 'state': {
            const d = ev.data || {};
            if (d.sessionPath) syncActiveSession(d.sessionPath, false);
            if (d.queue) setQueue(normalizeQueue(d.queue));
            if (d.isStreaming === true) syncProcessing(true);
            if (d.contextUsage) setContextUsage(d.contextUsage);
            void requestJson<SessionStats>('/api/v1/copilot/stats').then((r) => {
              if (r.ok && r.data) setStats(r.data);
            });
            if (d.thinkingLevel) setThinkingLevelState(d.thinkingLevel);
            if (d.model) setActiveModelId(d.model);
            if (typeof d.fastMode === 'boolean' || typeof d.autoCompact === 'boolean') {
              setEngineSettings((prev) => ({
                ...prev,
                fastMode: typeof d.fastMode === 'boolean' ? d.fastMode : prev.fastMode,
                autoCompaction:
                  typeof d.autoCompact === 'boolean' ? d.autoCompact : prev.autoCompaction,
              }));
            }
            if (Array.isArray(d.todoPhases)) {
              const mapStatus = (st: string): AgentTodo['status'] =>
                st === 'completed'
                  ? 'completed'
                  : st === 'in_progress'
                    ? 'in_progress'
                    : st === 'abandoned' || st === 'blocked'
                      ? 'failed'
                      : 'pending';
              const list: AgentTodo[] = [];
              d.todoPhases.forEach((ph: any, pi: number) =>
                (ph.tasks || []).forEach((t: any, ti: number) =>
                  list.push({ id: `${pi}_${ti}`, text: t.content, status: mapStatus(t.status) })
                )
              );
              setTodos(list);
            }
            break;
          }

          case 'notice': {
            if (ev.delta) setNotice({ level: ev.level || 'info', text: ev.delta });
            break;
          }

          case 'command_output': {
            const text: string = ev.delta || '';
            if (!text) break;
            if (silentCommandRef.current) {
              silentCommandRef.current = false;
              setNotice({ level: 'info', text: text.replace(/^Plugins reloaded\.?$/, 'Skills reloaded.') });
              break;
            }
            if (!isViewingActive()) break;
            const msgId = activeMessageIdRef.current;
            if (msgId) {
              setMessages((prev) =>
                prev.map((msg) =>
                  msg.id === msgId ? { ...msg, content: (msg.content ? msg.content + '\n\n' : '') + text } : msg
                )
              );
            } else {
              setMessages((prev) => [
                ...prev,
                { id: `c_${Date.now()}`, role: 'assistant', content: text, timestamp: Date.now() },
              ]);
            }
            break;
          }

          case 'compaction_start': {
            setNotice({ level: 'info', text: 'Compacting conversation to free context…' });
            break;
          }

          case 'compaction_end': {
            if (ev.data?.error) {
              setNotice({ level: 'error', text: `Compaction failed: ${ev.data.error}` });
            } else if (!ev.data?.aborted && !ev.data?.skipped) {
              setNotice(null);
              if (isViewingActive()) {
                setMessages((prev) => [
                  ...prev,
                  { id: `compact_${Date.now()}`, role: 'system', kind: 'compaction', content: '', timestamp: Date.now() },
                ]);
              }
            } else {
              setNotice(null);
            }
            break;
          }

          case 'retry_start': {
            setNotice({
              level: 'warning',
              text: `Retrying (${ev.data?.attempt}/${ev.data?.maxAttempts}): ${ev.delta || 'provider error'}`,
            });
            break;
          }

          case 'retry_end': {
            if (!ev.data?.success) {
              const formatted = formatCopilotError(ev.delta || 'Retries exhausted.');
              setNotice({ level: 'error', text: formatted.text, isQuota: formatted.isQuota });
              if (isViewingActive()) {
                const msgId = activeMessageIdRef.current || lastAssistantMsgIdRef.current;
                if (msgId) {
                  setMessages((prev) =>
                    prev.map((msg) =>
                      msg.id === msgId
                        ? { ...msg, content: msg.content || `Error: ${formatted.text}`, isStreaming: false }
                        : msg
                    )
                  );
                }
              }
              syncProcessing(false);
              setTurnStartedAt(null);
              activeMessageIdRef.current = null;
            }
            break;
          }

          case 'assistant_error': {
            // reason "aborted" is the user's Stop; anything else is a provider/model failure.
            const isAborted = ev.level === 'aborted';
            if (!isAborted) {
              const formatted = formatCopilotError(ev.delta || 'Model request failed.');
              setNotice({ level: 'error', text: formatted.text, isQuota: formatted.isQuota });
            }
            if (isViewingActive()) {
              const msgId = activeMessageIdRef.current || lastAssistantMsgIdRef.current;
              if (msgId) {
                const text = isAborted ? 'Stopped.' : `Error: ${ev.delta || 'the model request failed'}`;
                setMessages((prev) =>
                  prev.map((msg) =>
                    msg.id === msgId
                      ? { ...msg, content: msg.content ? `${msg.content}\n\n_${text}_` : `_${text}_` }
                      : msg
                  )
                );
              }
            }
            break;
          }

          case 'error': {
            const formatted = formatCopilotError(ev.delta || 'Engine error');
            setNotice({ level: 'error', text: formatted.text, isQuota: formatted.isQuota });
            if (isViewingActive()) {
              const msgId = activeMessageIdRef.current || lastAssistantMsgIdRef.current;
              if (msgId) {
                setMessages((prev) =>
                  prev.map((msg) =>
                    msg.id === msgId
                      ? { ...msg, content: msg.content || `Error: ${formatted.text}`, isStreaming: false }
                      : msg
                  )
                );
              }
            }
            syncProcessing(false);
            setTurnStartedAt(null);
            activeMessageIdRef.current = null;
            break;
          }

          case 'engine_exit': {
            syncProcessing(false);
            setTurnStartedAt(null);
            setQueue(EMPTY_QUEUE);
            setUiPrompt(null);
            setAskPrompt(null);
            setFormPrompt(null);
            activeMessageIdRef.current = null;
            void refreshEngine();
            break;
          }

          case 'session_info': {
            void refreshSessions();
            break;
          }

          case 'workdir': {
            void refreshEngine();
            void resetView();
            break;
          }

          case 'subagent_progress':
          case 'subagent': {
            const d = ev.data;
            if (!d?.id && d?.index === undefined) break;
            const key = d.id || `idx_${d.index}`;
            const now = Date.now();
            setSubagents((prev) => {
              const i = prev.findIndex(
                (x) => x.id === key || (d.index !== undefined && x.index === d.index && x.agent === d.agent)
              );
              const nextStatus = d.status || (i >= 0 ? prev[i].status : 'running');
              const isRunning = nextStatus === 'started' || nextStatus === 'running';
              const next: Subagent = {
                id: key,
                index: d.index ?? 0,
                agent: d.agent,
                description: d.id
                  ? d.description ?? d.id
                  : i >= 0
                    ? prev[i].description
                    : d.task ?? d.assignment,
                status: nextStatus,
                startedAt: i >= 0 ? prev[i].startedAt : d.lastUpdate || now,
                endedAt: isRunning ? undefined : i >= 0 ? prev[i].endedAt || now : now,
                lastUpdate: d.lastUpdate || now,
                detached: d.detached,
              };
              if (i >= 0) {
                const copy = [...prev];
                copy[i] = { ...prev[i], ...next, id: d.id || prev[i].id, status: nextStatus };
                return copy;
              }
              return [...prev, next];
            });
            break;
          }

          case 'ui_select': {
            setUiPrompt({
              id: ev.token,
              kind: 'select',
              title: ev.delta || 'Choose an option',
              options: ev.data?.options || [],
              approval: Boolean(ev.data?.approval),
            });
            break;
          }

          case 'ui_editor': {
            setUiPrompt({ id: ev.token, kind: 'editor', title: ev.delta || 'Edit', prefill: ev.placeholder });
            break;
          }

          case 'ui_form': {
            setFormPrompt({
              id: ev.token,
              html: typeof ev.data?.html === 'string' ? ev.data.html : '',
            });
            break;
          }

          case 'login_done': {
            setOauthPrompt(null);
            if (ev.isError) {
              const msg = ev.result || ev.delta || 'Sign-in failed.';
              setOauthError(msg);
              setNotice({ level: 'error', text: `Sign-in failed: ${msg}` });
            } else {
              setOauthError(null);
              setNotice({ level: 'info', text: 'Signed in.' });
            }
            void refreshEngine();
            break;
          }

          case 'ui_ask': {
            setAskPrompt({ id: ev.token, questions: ev.data?.questions || [] });
            break;
          }

          case 'ui_cancel': {
            setAskPrompt((prev) => (prev && prev.id === ev.token ? null : prev));
            setUiPrompt((prev) => (prev && prev.id === ev.token ? null : prev));
            setFormPrompt((prev) => (prev && prev.id === ev.token ? null : prev));
            break;
          }

          case 'thinking_level_changed': {
            if ((ev as any).thinkingLevel) {
              setThinkingLevelState((ev as any).thinkingLevel);
            }
            break;
          }

          case 'agent_end': {
            if (isViewingActive()) {
              const msgId = activeMessageIdRef.current;
              setMessages((prev) =>
                prev.map((msg) => {
                  if (msgId ? msg.id !== msgId && !msg.isStreaming : !msg.isStreaming) return msg;
                  return {
                    ...msg,
                    isStreaming: false,
                    approval: undefined,
                    toolCalls: msg.toolCalls?.map((t) =>
                      t.status === 'running' ? { ...t, status: 'completed' as const, endedAt: Date.now() } : t
                    ),
                  };
                })
              );
            }
            syncProcessing(false);
            setTurnStartedAt(null);
            setQueue(EMPTY_QUEUE);
            activeMessageIdRef.current = null;
            thinkingStartRef.current = null;
            void refreshEngine();
            void refreshSessions();
            break;
          }
        }
      } catch {
        // Ignore malformed SSE payloads
      }
    };

    eventSource.onerror = () => {
      // Auto-retrying
    };

    return () => {
      eventSource.close();
    };
  }, [isViewingActive, loadHistory, refreshEngine, refreshSessions, resetView, syncActiveSession, syncProcessing]);

  // Set Autonomy Mode
  const setAutonomyMode = useCallback(
    async (mode: AutonomyMode) => {
      const prevMode = status.autonomyMode;
      setStatus((prev) => ({ ...prev, autonomyMode: mode }));
      const res = await requestJson('/api/v1/copilot/mode', {
        method: 'POST',
        body: JSON.stringify({ mode }),
      });
      if (!res.ok) {
        setStatus((prev) => ({ ...prev, autonomyMode: prevMode }));
        setNotice({ level: 'error', text: res.error || 'Could not change approval mode' });
        return;
      }
      await refreshEngine();
    },
    [refreshEngine, status.autonomyMode]
  );

  // Send prompt or steer/queue when busy; returns true when accepted so caller knows whether to clear draft
  const sendPrompt = useCallback(
    async (
      messageText: string,
      attachedFiles: string[] = [],
      images: Array<{ data: string; mimeType: string; name?: string }> = [],
      overrideMode?: 'steer' | 'followUp'
    ): Promise<boolean> => {
      if (!messageText.trim() && images.length === 0) return false;

      if (isViewingOtherWhileBusy) {
        setNotice({
          level: 'warning',
          text: 'Switch back to the running conversation to send or steer.',
        });
        return false;
      }

      let fullPrompt = messageText.trim();
      if (attachedFiles.length > 0) {
        fullPrompt = `${attachedFiles.map((f) => `@${f}`).join(' ')}${fullPrompt ? `\n\n${fullPrompt}` : ''}`;
      }

      const cleanImages = images.map((i) => ({ data: i.data, mimeType: i.mimeType }));

      if (isProcessingRef.current) {
        const modeToUse = overrideMode || busyMode;
        const queued = await requestJson('/api/v1/copilot/queue', {
          method: 'POST',
          body: JSON.stringify({ message: fullPrompt, mode: modeToUse, images: cleanImages }),
        });
        if (queued.ok) {
          setQueue((prev) => ({
            ...prev,
            steering:
              modeToUse === 'steer' && prev.steering[prev.steering.length - 1] !== fullPrompt
                ? [...prev.steering, fullPrompt]
                : prev.steering,
            followUp:
              modeToUse === 'followUp' && prev.followUp[prev.followUp.length - 1] !== fullPrompt
                ? [...prev.followUp, fullPrompt]
                : prev.followUp,
          }));
          return true;
        }
        setNotice({ level: 'error', text: queued.error || 'Could not steer the running turn' });
        return false;
      }

      const now = Date.now();
      const userMsg: CopilotMessage = {
        id: `u_${now}`,
        role: 'user',
        content: messageText.trim(),
        attached: attachedFiles.length ? attachedFiles : undefined,
        images: images.length ? cleanImages : undefined,
        timestamp: now,
      };

      const assistantId = `a_${now}`;
      const assistantMsg: CopilotMessage = {
        id: assistantId,
        role: 'assistant',
        content: '',
        timestamp: now,
        isStreaming: true,
      };

      activeMessageIdRef.current = assistantId;
      lastAssistantMsgIdRef.current = assistantId;
      thinkingStartRef.current = null;
      syncProcessing(true);
      setTurnStartedAt(now);

      setMessages((prev) => [...prev, userMsg, assistantMsg]);

      let keepStreaming = false;
      try {
        const MAX_ATTEMPTS = 3;
        let res: ApiResult<Record<string, unknown>> | undefined;
        for (let attempt = 1; attempt <= MAX_ATTEMPTS; attempt++) {
          res = await requestJson('/api/v1/copilot/prompt', {
            method: 'POST',
            body: JSON.stringify({
              message: fullPrompt,
              images: cleanImages,
            }),
          });

          if (res.ok) {
            setNotice(null);
            break;
          }

          const isNetworkErr =
            res.error === 'Cannot reach the server' || [502, 503, 504].includes(res.status || 0);
          if (attempt < MAX_ATTEMPTS && isNetworkErr) {
            setNotice({
              level: 'warning',
              text: `Connecting to server (${attempt}/${MAX_ATTEMPTS})…`,
            });
            await new Promise((r) => setTimeout(r, attempt * 600));
          } else {
            break;
          }
        }

        if (res?.ok) {
          keepStreaming = true;
          return true;
        }

        const errText = res?.error || 'Server unreachable. Please try again.';
        setNotice({ level: 'error', text: errText });
        setMessages((prev) =>
          prev.map((msg) =>
            msg.id === assistantId
              ? {
                  ...msg,
                  content: `⚠️ **Unable to send message** (${errText}).`,
                  isStreaming: false,
                }
              : msg
          )
        );
        return false;
      } finally {
        if (!keepStreaming) {
          syncProcessing(false);
          setTurnStartedAt(null);
          activeMessageIdRef.current = null;
        }
      }
    },
    [busyMode, isViewingOtherWhileBusy, syncProcessing]
  );

  const removeQueued = useCallback(
    async (
      message: string,
      queueType: 'steering' | 'followUp'
    ): Promise<{ removed: boolean; text: string; images?: Array<{ data: string; mimeType: string }> }> => {
      const res = await requestJson<{
        removed: boolean;
        images?: Array<{ data: string; mimeType: string }>;
      }>('/api/v1/copilot/queue/remove', {
        method: 'POST',
        body: JSON.stringify({ message, queue: queueType }),
      });
      if (res.ok && res.data?.removed) {
        setQueue((prev) => ({
          ...prev,
          [queueType]: prev[queueType].filter((m, idx) => {
            if (queueType === 'steering' && idx < prev.liveSteered) return true;
            return m !== message;
          }),
        }));
        return { removed: true, text: message, images: res.data.images };
      }
      if (!res.ok) {
        setNotice({ level: 'error', text: res.error || 'Could not remove queued message' });
      }
      return { removed: false, text: message };
    },
    []
  );

  const promoteQueued = useCallback(async (message: string) => {
    const res = await requestJson<{ promoted: boolean }>('/api/v1/copilot/queue/promote', {
      method: 'POST',
      body: JSON.stringify({ message }),
    });
    if (res.ok && res.data?.promoted) {
      setQueue((prev) => ({
        ...prev,
        followUp: prev.followUp.filter((m) => m !== message),
        steering: [...prev.steering, message],
      }));
    } else if (!res.ok) {
      setNotice({ level: 'error', text: res.error || 'Could not promote follow-up' });
    }
  }, []);

  const deliverQueuedNow = useCallback(async () => {
    const res = await requestJson('/api/v1/copilot/queue/deliver', { method: 'POST', body: '{}' });
    if (!res.ok) {
      setNotice({ level: 'error', text: res.error || 'Could not deliver queued message' });
    }
  }, []);

  // Confirm safe mode approval
  const confirmApproval = useCallback(async (id: string, confirmed: boolean) => {
    await requestJson('/api/v1/copilot/confirm', {
      method: 'POST',
      body: JSON.stringify({ id, confirmed }),
    });

    setMessages((prev) =>
      prev.map((msg) => (msg.approval?.id === id ? { ...msg, approval: undefined } : msg))
    );
  }, []);

  // Abort active execution cleanly and return any withdrawn queued drafts
  const abort = useCallback(async (): Promise<RestoredQueuedMessage[]> => {
    const res = await requestJson<{
      status: string;
      restored?: {
        steering?: RestoredQueuedMessage[];
        followUp?: RestoredQueuedMessage[];
      };
    }>('/api/v1/copilot/abort', { method: 'POST' });

    if (!res.ok) {
      setNotice({ level: 'error', text: res.error || 'Could not stop the active turn' });
      return [];
    }

    const msgId = activeMessageIdRef.current || lastAssistantMsgIdRef.current;
    if (isViewingActive()) {
      setMessages((prev) =>
        prev.map((msg) =>
          msg.id === msgId || msg.isStreaming || msg.approval
            ? {
                ...msg,
                isStreaming: false,
                approval: undefined,
                toolCalls: msg.toolCalls?.map((t) =>
                  t.status === 'running'
                    ? { ...t, status: 'failed' as const, result: t.result || 'Stopped', endedAt: Date.now() }
                    : t
                ),
              }
            : msg
        )
      );
    }

    syncProcessing(false);
    setTurnStartedAt(null);
    setQueue(EMPTY_QUEUE);
    setAskPrompt(null);
    setUiPrompt(null);
    setFormPrompt(null);
    activeMessageIdRef.current = null;
    thinkingStartRef.current = null;

    const restored = res.data?.restored;
    if (!restored) return [];
    return [...(restored.steering || []), ...(restored.followUp || [])];
  }, [isViewingActive, syncProcessing]);

  // Change where omp runs: workspace root, one site, or a throw-away temp dir.
  const setWorkDir = useCallback(
    async (kind: WorkDir['kind'], appId?: string) => {
      const res = await requestJson<WorkDir>('/api/v1/copilot/workdir', {
        method: 'POST',
        body: JSON.stringify({ kind, appId: appId || '' }),
      });
      if (res.ok && res.data) {
        setWorkDirState(res.data);
        setTodos([]);
        await refreshEngine();
      } else {
        setNotice({ level: 'error', text: res.error || 'Could not change directory' });
      }
      return !!res.ok;
    },
    [refreshEngine]
  );

  const reloadSkills = useCallback(async () => {
    silentCommandRef.current = true;
    const res = await requestJson('/api/v1/copilot/prompt', {
      method: 'POST',
      body: JSON.stringify({ message: '/reload-plugins' }),
    });
    if (!res.ok) {
      silentCommandRef.current = false;
      setNotice({ level: 'error', text: res.error || 'Could not reload skills' });
    }
    window.setTimeout(() => (silentCommandRef.current = false), 5000);
  }, []);

  const compactContext = useCallback(async () => {
    setNotice({ level: 'info', text: 'Compacting conversation…' });
    const res = await requestJson<{ skipped?: boolean; summary?: string }>('/api/v1/copilot/compact', {
      method: 'POST',
      body: '{}',
    });
    if (!res.ok) {
      setNotice({ level: 'error', text: res.error || 'Compaction failed' });
    } else if (res.data?.skipped) {
      setNotice({ level: 'info', text: 'Nothing to compact yet.' });
    } else {
      setNotice(null);
    }
    return !!res.ok;
  }, []);

  const setBusyMode = useCallback(async (mode: 'steer' | 'followUp') => {
    setBusyModeState(mode);
    setEngineSettings((prev) => ({ ...prev, busyMode: mode }));
    try {
      localStorage.setItem(BUSY_MODE_STORAGE_KEY, mode);
    } catch {}
    const res = await requestJson<EngineSettings>('/api/v1/copilot/settings', {
      method: 'POST',
      body: JSON.stringify({ key: 'busy_mode', value: mode }),
    });
    if (res.ok && res.data) {
      setEngineSettings(res.data);
    }
  }, []);

  const setEngineSetting = useCallback(
    async (key: 'fast_mode' | 'auto_compaction' | 'auto_retry', enabled: boolean) => {
      const res = await requestJson<EngineSettings>('/api/v1/copilot/settings', {
        method: 'POST',
        body: JSON.stringify({ key, enabled }),
      });
      if (res.ok && res.data) setEngineSettings(res.data);
      else setNotice({ level: 'error', text: res.error || 'Could not update setting' });
    },
    []
  );

  const submitUiInput = useCallback(async (id: string, value: string) => {
    await requestJson('/api/v1/copilot/input', {
      method: 'POST',
      body: JSON.stringify({ id, value }),
    });
    setUiPrompt(null);
  }, []);

  const submitForm = useCallback(async (id: string, data: Record<string, unknown> | null) => {
    await requestJson('/api/v1/copilot/form', {
      method: 'POST',
      body: JSON.stringify(data === null ? { id, cancel: true } : { id, data }),
    });
    setFormPrompt(null);
  }, []);

  const cancelSubagent = useCallback(async (id: string) => {
    await requestJson('/api/v1/copilot/subagents/cancel', {
      method: 'POST',
      body: JSON.stringify({ id }),
    });
  }, []);

  const submitAnswers = useCallback(
    async (
      id: string,
      answers: Array<{ id: string; selectedOptions: string[]; customInput?: string }> | null
    ) => {
      await requestJson('/api/v1/copilot/answers', {
        method: 'POST',
        body: JSON.stringify(answers ? { id, answers } : { id, cancel: true }),
      });
      setAskPrompt(null);
    },
    []
  );

  const uploadFile = useCallback(async (file: File): Promise<string | null> => {
    const form = new FormData();
    form.append('file', file);
    const res = await requestJson<{ path: string }>('/api/v1/copilot/upload', { method: 'POST', body: form });
    if (res.ok && res.data?.path) return res.data.path;
    setNotice({ level: 'error', text: res.error || `Could not upload ${file.name}` });
    return null;
  }, []);

  const removeProvider = useCallback(
    async (providerId: string) => {
      const acc = await requestJson<{ accounts: Array<{ credentialId: number }> }>(
        `/api/v1/copilot/accounts?provider=${encodeURIComponent(providerId)}`
      );
      for (const a of acc.data?.accounts || []) {
        await requestJson('/api/v1/copilot/logout', {
          method: 'POST',
          body: JSON.stringify({ providerId, credentialId: a.credentialId }),
        });
      }
      await requestJson('/api/v1/copilot/providers', {
        method: 'POST',
        body: JSON.stringify({ [`${providerId}_api_key`]: '' }),
      });
      await refreshEngine();
    },
    [refreshEngine]
  );

  const forkChat = useCallback(async () => {
    const res = await requestJson('/api/v1/copilot/fork', { method: 'POST', body: '{}' });
    if (!res.ok) setNotice({ level: 'error', text: res.error || 'Could not fork' });
    else await resetView();
  }, [resetView]);

  const handoffChat = useCallback(async () => {
    setNotice({ level: 'info', text: 'Summarising this chat into a fresh one…' });
    const res = await requestJson('/api/v1/copilot/handoff', { method: 'POST', body: '{}' });
    if (!res.ok) setNotice({ level: 'error', text: res.error || 'Hand-off failed' });
    else await resetView();
  }, [resetView]);

  const exportChat = useCallback(() => {
    const a = document.createElement('a');
    a.href = '/api/v1/copilot/export';
    a.download = 'conversation.html';
    document.body.appendChild(a);
    a.click();
    a.remove();
  }, []);

  const dismissNotice = useCallback(() => setNotice(null), []);
  const clearOAuthError = useCallback(() => setOauthError(null), []);

  const clearCurrentChat = createNewChat;

  return {
    sessions,
    activeSessionId,
    viewingSessionId,
    isViewingOtherWhileBusy,
    switchSession,
    jumpToRunningSession,
    createNewChat,
    deleteSession,
    messages,
    models,
    activeModel,
    selectModel,
    thinkingLevel,
    availableThinkingLevels,
    setThinkingLevel,
    workDir,
    setWorkDir,
    engineSettings,
    setEngineSetting,
    compactContext,
    reloadSkills,
    forkChat,
    handoffChat,
    exportChat,
    notice,
    dismissNotice,
    uiPrompt,
    submitUiInput,
    formPrompt,
    submitForm,
    todos,
    subagents,
    cancelSubagent,
    removeProvider,
    stats,
    askPrompt,
    submitAnswers,
    uploadFile,
    providers,
    loginProviders,
    oauthPrompt,
    oauthError,
    clearOAuthError,
    startOAuthLogin,
    submitOAuthInput,
    saveProviders,
    status,
    setAutonomyMode,
    isProcessing,
    turnStartedAt,
    queue,
    busyMode,
    setBusyMode,
    removeQueued,
    promoteQueued,
    deliverQueuedNow,
    connectionError,
    sendPrompt,
    confirmApproval,
    abort,
    clearCurrentChat,
    refreshEngine,
    contextUsage,
    slashCommands,
  };
}
