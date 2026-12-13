import { renderHook, act, waitFor, render, screen, fireEvent, cleanup } from '@testing-library/react';
import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';
import { useCopilot } from '../features/copilot/useCopilot';
import { FormDialog } from '../features/copilot/FormDialog';
import { QueueTray } from '../features/copilot/QueueTray';
import { Composer } from '../components/ui/composer';
import { ProviderAuthModal } from '../features/copilot/ProviderAuthModal';

class MockEventSource {
  static instances: MockEventSource[] = [];
  url: string;
  onopen: ((ev: Event) => void) | null = null;
  onmessage: ((ev: MessageEvent) => void) | null = null;
  onerror: ((ev: Event) => void) | null = null;
  closed = false;

  constructor(url: string) {
    this.url = url;
    MockEventSource.instances.push(this);
  }

  close() {
    this.closed = true;
  }

  emitMessage(payload: unknown) {
    this.onmessage?.({ data: JSON.stringify(payload) } as MessageEvent);
  }
}

function jsonResp(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'content-type': 'application/json' },
  });
}

describe('useCopilot & FormDialog', () => {
  const originalFetch = globalThis.fetch;
  const originalEventSource = globalThis.EventSource;

  let historyPayload: Record<string, any>;
  let previewHistoryMessages: Array<Record<string, any>>;
  let fetchMock: ReturnType<typeof vi.fn>;

  beforeEach(() => {
    localStorage.clear();
    MockEventSource.instances = [];
    historyPayload = {
      active: false,
      activeSessionPath: '/data/sessions/s1.jsonl',
      messages: [],
    };
    previewHistoryMessages = [
      { id: 's2-u1', role: 'user', content: 'Old session prompt', timestamp: 100 },
      { id: 's2-a1', role: 'assistant', content: 'Old session answer', timestamp: 101 },
    ];

    vi.stubGlobal('EventSource', MockEventSource as unknown as typeof EventSource);

    fetchMock = vi.fn(async (input: RequestInfo | URL, _init?: RequestInit) => {
      const url = typeof input === 'string' ? input : input.toString();
      if (url === '/api/v1/copilot/status') {
        return jsonResp({
          running: true,
          active: false,
          autonomyMode: 'write',
          activeSessionPath: '/data/sessions/s1.jsonl',
          activeSessionId: 's1',
        });
      }
      if (url === '/api/v1/copilot/models') {
        return jsonResp({
          active: 'gpt-5',
          thinkingLevel: 'low',
          availableThinkingLevels: ['low', 'high'],
          models: [{ id: 'gpt-5', name: 'GPT-5', provider: 'openai', reasoning: true }],
        });
      }
      if (url === '/api/v1/copilot/commands') return jsonResp({ commands: [] });
      if (url === '/api/v1/copilot/workdir') return jsonResp({ kind: 'root', path: '/data/sites' });
      if (url === '/api/v1/copilot/settings') {
        return jsonResp({ fastMode: false, autoCompaction: true, autoRetry: true });
      }
      if (url === '/api/v1/copilot/providers') return jsonResp({ loginProviders: [] });
      if (url === '/api/v1/copilot/subagents') return jsonResp({ subagents: [] });
      if (url === '/api/v1/copilot/sessions') {
        return jsonResp({
          sessions: [
            {
              scope: 'root',
              path: '/data/sessions/s1.jsonl',
              id: 's1',
              title: 'Running Session',
              updatedAt: 2000,
              current: true,
            },
            {
              scope: 'root',
              path: '/data/sessions/s2.jsonl',
              id: 's2',
              title: 'Older Session',
              updatedAt: 1000,
              current: false,
            },
          ],
        });
      }
      if (url === '/api/v1/copilot/history') {
        return jsonResp(historyPayload);
      }
      if (url.startsWith('/api/v1/copilot/sessions/history?')) {
        return jsonResp({ path: '/data/sessions/s2.jsonl', messages: previewHistoryMessages });
      }
      if (url === '/api/v1/copilot/queue') {
        return jsonResp({ ok: true });
      }
      if (url === '/api/v1/copilot/abort') {
        return jsonResp({
          status: 'aborted',
          restored: {
            steering: [{ text: 'check nginx first' }],
            followUp: [{ text: 'then summarize' }],
          },
        });
      }
      return jsonResp({ ok: true });
    });

    globalThis.fetch = fetchMock as unknown as typeof fetch;
  });

  afterEach(() => {
    cleanup();
    globalThis.fetch = originalFetch;
    if (originalEventSource) {
      vi.stubGlobal('EventSource', originalEventSource);
    }
    vi.restoreAllMocks();
  });

  it('recovers active mid-turn stream from SSE snapshot, appends text_delta atomically, supports steer queue, read-only switch, and abort draft restore', async () => {
    const { result } = renderHook(() => useCopilot());

    await waitFor(() => {
      expect(MockEventSource.instances.length).toBe(1);
      expect(result.current.activeSessionId).toBe('/data/sessions/s1.jsonl');
    });
    const es = MockEventSource.instances[0];

    // Update history endpoint to reflect mid-turn server state after a page reload
    historyPayload = {
      active: true,
      activeSessionPath: '/data/sessions/s1.jsonl',
      liveTurn: {
        active: true,
        sessionPath: '/data/sessions/s1.jsonl',
        startedAt: 5000,
        queue: { steering: [], followUp: [], liveSteered: 0 },
      },
      messages: [
        { id: 'u1', role: 'user', content: 'Deploy status?', timestamp: 4990 },
        { id: 'a1', role: 'assistant', content: 'Checking ', timestamp: 5000 },
      ],
    };

    act(() => {
      es.emitMessage({
        type: 'snapshot',
        data: { active: true, sessionPath: '/data/sessions/s1.jsonl', startedAt: 5000 },
      });
    });

    await waitFor(() => {
      expect(result.current.isProcessing).toBe(true);
      expect(result.current.messages).toHaveLength(2);
      expect(result.current.messages[1].content).toBe('Checking ');
      expect(result.current.messages[1].isStreaming).toBe(true);
    });

    act(() => {
      es.emitMessage({ type: 'text_delta', delta: 'containers…' });
    });

    expect(result.current.messages[1].content).toBe('Checking containers…');

    // Busy send routes through /api/v1/copilot/queue with mode="steer" and does not append a premature user bubble
    let steerAccepted = false;
    await act(async () => {
      steerAccepted = await result.current.sendPrompt('check logs too');
    });
    expect(steerAccepted).toBe(true);
    const queueCall = fetchMock.mock.calls.find(([u]) => u === '/api/v1/copilot/queue');
    expect(queueCall).toBeDefined();
    expect(JSON.parse(String(queueCall?.[1]?.body))).toEqual({
      message: 'check logs too',
      mode: 'steer',
      images: [],
    });
    expect(fetchMock.mock.calls.some(([u]) => u === '/api/v1/copilot/prompt')).toBe(false);
    expect(result.current.queue.steering).toEqual(['check logs too']);
    expect(result.current.messages).toHaveLength(2);

    // Emit running tool on active session before browsing another session read-only
    act(() => {
      es.emitMessage({
        type: 'tool_start',
        toolCallId: 'tc_1',
        toolName: 'bash',
        toolArgs: '{"command":"docker ps"}',
      });
    });
    expect(result.current.messages[1].toolCalls?.[0]?.status).toBe('running');

    // Switch to another session read-only while turn runs
    await act(async () => {
      await result.current.switchSession('/data/sessions/s2.jsonl');
    });
    expect(result.current.isViewingOtherWhileBusy).toBe(true);
    expect(result.current.viewingSessionId).toBe('/data/sessions/s2.jsonl');
    expect(result.current.messages[0].content).toBe('Old session prompt');
    expect(fetchMock.mock.calls.some(([u]) => u === '/api/v1/copilot/sessions/open')).toBe(false);
    expect(
      fetchMock.mock.calls.some(([u]) => String(u).includes('/api/v1/copilot/sessions/history?path='))
    ).toBe(true);

    // Cannot send while viewing non-active session read-only
    let blockedSend = true;
    await act(async () => {
      blockedSend = await result.current.sendPrompt('blocked');
    });
    expect(blockedSend).toBe(false);

    // Jump back to running session
    await act(async () => {
      await result.current.jumpToRunningSession();
    });
    expect(result.current.isViewingOtherWhileBusy).toBe(false);
    expect(result.current.viewingSessionId).toBe('/data/sessions/s1.jsonl');

    // Abort restores queued drafts and marks running streaming/tools stopped
    let restored: Array<{ text: string }> = [];
    await act(async () => {
      restored = await result.current.abort();
    });
    expect(result.current.isProcessing).toBe(false);
    expect(result.current.messages.some((m) => m.isStreaming)).toBe(false);
    expect(restored).toEqual([{ text: 'check nginx first' }, { text: 'then summarize' }]);
  });

  it('FormDialog parses omp form HTML safely with DOMParser, blocks script injection, and submits structured fields', () => {
    (window as unknown as { __xss?: number }).__xss = undefined;
    const onSubmit = vi.fn();
    const onCancel = vi.fn();

    render(
      <FormDialog
        prompt={{
          id: 'form_1',
          html: `
            <form>
              <h2>Deploy Configuration</h2>
              <script>window.__xss = 1;</script>
              <p>Select target runtime settings.</p>
              <label for="env-input">Environment</label>
              <input id="env-input" name="env" value="staging" required />
              <fieldset>
                <legend>Rollout Mode</legend>
                <label><input type="radio" name="mode" value="fast" checked />Fast</label>
                <label><input type="radio" name="mode" value="safe" />Safe</label>
              </fieldset>
              <button type="submit">Apply Changes</button>
            </form>
          `,
        }}
        onSubmit={onSubmit}
        onCancel={onCancel}
      />
    );

    expect((window as unknown as { __xss?: number }).__xss).toBeUndefined();
    expect(document.querySelector('script')).toBeNull();
    expect(screen.getByText('Deploy Configuration')).toBeInTheDocument();

    const envInput = screen.getByLabelText('Environment') as HTMLInputElement;
    fireEvent.change(envInput, { target: { value: 'production' } });

    const safeBtn = screen.getByRole('button', { name: 'Safe' });
    fireEvent.click(safeBtn);

    const submitBtn = screen.getByRole('button', { name: 'Apply Changes' });
    fireEvent.click(submitBtn);

    expect(onSubmit).toHaveBeenCalledTimes(1);
    expect(onSubmit).toHaveBeenCalledWith({
      env: 'production',
      mode: 'safe',
    });
  });

  it('QueueTray stays hidden when queue is empty and Composer keeps stop/send clean while running', () => {
    const onDeliverNow = vi.fn();
    const onPromote = vi.fn();
    const onRemove = vi.fn();

    const { container, rerender } = render(
      <QueueTray
        queue={{ steering: [], followUp: [], liveSteered: 0 }}
        onDeliverNow={onDeliverNow}
        onPromote={onPromote}
        onRemove={onRemove}
      />
    );
    expect(container.firstChild).toBeNull();

    rerender(
      <QueueTray
        queue={{ steering: ['check nginx'], followUp: ['summarize logs'], liveSteered: 0 }}
        onDeliverNow={onDeliverNow}
        onPromote={onPromote}
        onRemove={onRemove}
      />
    );
    expect(screen.getByText('Steer queued')).toBeInTheDocument();
    expect(screen.getByText('Follow-up queued')).toBeInTheDocument();

    fireEvent.click(screen.getByRole('button', { name: /send now/i }));
    expect(onDeliverNow).toHaveBeenCalledTimes(1);

    fireEvent.click(screen.getByRole('button', { name: /^steer$/i }));
    expect(onPromote).toHaveBeenCalledWith('summarize logs');

    fireEvent.click(screen.getByRole('button', { name: /remove and edit queued steer/i }));
    expect(onRemove).toHaveBeenCalledWith('check nginx', 'steering');

    cleanup();
    const onStop = vi.fn();
    const onSubmit = vi.fn();
    const { rerender: rerenderComposer } = render(
      <Composer
        value=""
        onValueChange={() => {}}
        onStop={onStop}
        onSubmit={onSubmit}
        running={true}
        sendLabel="Steer"
      />
    );
    expect(screen.getByRole('button', { name: 'Stop' })).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: 'Steer' })).toBeNull();

    rerenderComposer(
      <Composer
        value="check logs"
        onValueChange={() => {}}
        onStop={onStop}
        onSubmit={onSubmit}
        running={true}
        sendLabel="Steer"
      />
    );
    expect(screen.getByRole('button', { name: 'Stop' })).toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Steer' })).toBeEnabled();
  });

  it('ProviderAuthModal unifies OAuth & API keys under Providers, uses short tab names, and persists Settings busyMode', async () => {
    const onSaveProviders = vi.fn().mockResolvedValue(true);
    const onStartOAuth = vi.fn();
    const onBusyModeChange = vi.fn();
    const onSetEngineSetting = vi.fn().mockResolvedValue(undefined);

    render(
      <ProviderAuthModal
        isOpen={true}
        onClose={() => {}}
        providers={{ deepseek: { configured: true, maskedKey: 'sk-1••••9999' } }}
        loginProviders={[
          { id: 'anthropic', name: 'Anthropic', authenticated: false },
          { id: 'github-copilot', name: 'GitHub Copilot', authenticated: true },
        ]}
        oauthPrompt={null}
        onStartOAuth={onStartOAuth}
        onSubmitOAuthInput={vi.fn().mockResolvedValue(true)}
        onRemoveProvider={vi.fn().mockResolvedValue(undefined)}
        onSaveProviders={onSaveProviders}
        engineSettings={{ fastMode: false, autoCompaction: true, autoRetry: true, busyMode: 'steer' }}
        onSetEngineSetting={onSetEngineSetting}
        busyMode="steer"
        onBusyModeChange={onBusyModeChange}
      />
    );

    // Three concise tabs: Providers, Settings, Secrets (no separate API Keys tab)
    expect(screen.getByRole('tab', { name: /providers/i })).toBeInTheDocument();
    expect(screen.getByRole('tab', { name: /^settings$/i })).toBeInTheDocument();
    expect(screen.getByRole('tab', { name: /^secrets$/i })).toBeInTheDocument();
    expect(screen.queryByRole('tab', { name: /api keys/i })).toBeNull();

    // Anthropic supports both Sign in and API Key inline inside Providers tab
    expect(screen.getByText('Anthropic')).toBeInTheDocument();
    const apiKeyButtons = screen.getAllByRole('button', { name: /api key/i });
    expect(apiKeyButtons.length).toBeGreaterThan(0);
    fireEvent.click(apiKeyButtons[0]);

    const keyInput = screen.getByPlaceholderText('sk-ant-...');
    fireEvent.change(keyInput, { target: { value: 'sk-ant-test123' } });
    fireEvent.click(screen.getByRole('button', { name: /^save$/i }));
    await waitFor(() => {
      expect(onSaveProviders).toHaveBeenCalledWith({ anthropic_api_key: 'sk-ant-test123' });
    });

    // Settings tab exposes Busy Send Behavior (Steer vs Follow-up) and Engine Behavior toggles
    fireEvent.click(screen.getByRole('tab', { name: /^settings$/i }));
    const followUpRadio = screen.getByRole('radio', { name: /follow-up/i });
    fireEvent.click(followUpRadio);
    expect(onBusyModeChange).toHaveBeenCalledWith('followUp');

    const fastSwitch = screen.getByRole('switch', { name: /fast mode/i });
    fireEvent.click(fastSwitch);
    await waitFor(() => {
      expect(onSetEngineSetting).toHaveBeenCalledWith('fast_mode', true);
    });
  });

  it('useCopilot honors persisted Follow-up busyMode from /api/v1/copilot/settings when sending mid-turn', async () => {
    fetchMock.mockImplementation(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = typeof input === 'string' ? input : input.toString();
      if (url === '/api/v1/copilot/settings') {
        if (init?.method === 'POST') {
          return jsonResp({ fastMode: false, autoCompaction: true, autoRetry: true, busyMode: 'followUp' });
        }
        return jsonResp({ fastMode: false, autoCompaction: true, autoRetry: true, busyMode: 'followUp' });
      }
      if (url === '/api/v1/copilot/status') {
        return jsonResp({
          running: true,
          active: true,
          autonomyMode: 'write',
          activeSessionPath: '/data/sessions/s1.jsonl',
          activeSessionId: 's1',
        });
      }
      if (url === '/api/v1/copilot/models') {
        return jsonResp({ active: 'gpt-5', thinkingLevel: 'low', availableThinkingLevels: ['low'], models: [] });
      }
      if (url === '/api/v1/copilot/commands') return jsonResp({ commands: [] });
      if (url === '/api/v1/copilot/workdir') return jsonResp({ kind: 'root', path: '/data/sites' });
      if (url === '/api/v1/copilot/providers') return jsonResp({ loginProviders: [] });
      if (url === '/api/v1/copilot/subagents') return jsonResp({ subagents: [] });
      if (url === '/api/v1/copilot/sessions') return jsonResp({ sessions: [] });
      if (url === '/api/v1/copilot/history') return jsonResp({ active: true, messages: [] });
      return jsonResp({ ok: true });
    });

    const { result } = renderHook(() => useCopilot());
    await waitFor(() => {
      expect(result.current.busyMode).toBe('followUp');
      expect(result.current.isProcessing).toBe(true);
    });

    await act(async () => {
      await result.current.sendPrompt('run after current');
    });

    const queueCall = fetchMock.mock.calls.find(([u]) => u === '/api/v1/copilot/queue');
    expect(queueCall).toBeDefined();
    expect(JSON.parse(String(queueCall?.[1]?.body))).toEqual({
      message: 'run after current',
      mode: 'followUp',
      images: [],
    });
  });
});
