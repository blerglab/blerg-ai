// BLG-836: two browser tabs/windows on the same account, both pointed at workspace A's
// localStorage tab-state key (`sessionTabsKey`), neither aware of the other (no `storage` event
// listener in useSessionTabs.ts). Confirmed cause: a second, idle window still holding a stale
// "Marketing active" can re-flush that stale value over whatever the first window legitimately
// wrote (Main) the moment it makes ANY state-changing render of its own (even a no-op reselect of
// its own already-active tab) — useSessionTabs' save effect persists the whole in-memory blob on
// every change, and useSessionTabs only re-reads that blob (`read()`) when its own `key` changes
// (leaving/returning to a workspace), never on a live `storage` event. The fix (useSessionTabs.ts,
// `flushSave`): a write that did not itself change this window's own active/focused selection since
// its own last write adopts whatever is currently on disk for active/focused/layout instead of
// re-asserting its own stale copy, so only a genuine local selection change can override another
// window's newer one.
import { beforeEach, afterEach, expect, it, vi } from 'vitest'
import { useEffect } from 'react'
import { act, fireEvent, render, within } from '@testing-library/react'
import { MemoryRouter, Route, Routes, useNavigate } from 'react-router-dom'
import { page } from 'vitest/browser'
import { useTranscriptStore, type AgentEvent } from '@blerglab/chat'
import SessionDetail from './SessionDetail'
import CommandPaletteProvider from './CommandPalette'
import { useSessionStore } from '../hooks/useSessionStore'
import { makeDaemon, makeSession } from '../test/fixtures'
import { sessionTabsKey } from '../hooks/useSessionTabs'
import { resetSessionRetentionForTest } from '../lib/sessionRetention'
import { invalidateChatTransport } from '../lib/chatTransport'
import { send } from '../test/wsMock'
import '../index.css'
import '@blerglab/chat/blerg.css'

vi.mock('../ws', () => import('../test/wsMock'))
vi.mock('../authClient', async original => ({ ...await original<typeof import('../authClient')>(), getAccessToken: () => `x.${btoa(JSON.stringify({ sub: 'person-a', exp: 9999999999 }))}.x`, ensureFreshToken: async () => true }))
const apiFetch = vi.hoisted(() => vi.fn())
vi.mock('../apiFetch', () => ({ apiFetch }))

const json = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status, headers: { 'Content-Type': 'application/json' } })
const ev = (session: string, seq: number, text: string): AgentEvent => ({ session_id: session, client_event_id: `${session}-${seq}`, seq, ts: '2026-11-25T12:00:00Z', kind: 'user_message', payload: { text, source: 'chat' } } as AgentEvent)
const ACCOUNT = 'person-a'
const KEY = sessionTabsKey(ACCOUNT, 'sess-a')

function seedSessions() {
  useSessionStore.setState({
    daemons: [makeDaemon()],
    sessions: [
      makeSession({ id: 'sess-a', kind: 'agent', status: 'idle', title: 'Workspace A' }),
      makeSession({ id: 'channel', kind: 'agent', status: 'idle', title: 'Marketing', parent_session_id: 'sess-a' }),
      makeSession({ id: 'sess-b', kind: 'agent', status: 'idle', title: 'Workspace B' }),
    ],
    inventoryComplete: true,
  })
}

beforeEach(() => {
  resetSessionRetentionForTest()
  useTranscriptStore.setState({ sessions: {} })
  const transcript = useTranscriptStore.getState()
  transcript.ingestMany('sess-a', [ev('sess-a', 1, 'Main: ship the widget')])
  transcript.ingestReplayDone('sess-a', { lastSeq: 1, hasMore: false })
  transcript.ingestMany('channel', [ev('channel', 1, 'Marketing: review the campaign')])
  transcript.ingestReplayDone('channel', { lastSeq: 1, hasMore: false })
  transcript.ingestMany('sess-b', [ev('sess-b', 1, 'Workspace B main')])
  transcript.ingestReplayDone('sess-b', { lastSeq: 1, hasMore: false })
  seedSessions()
  localStorage.clear()
  apiFetch.mockReset().mockImplementation(async (url: string) => {
    if (url.includes('/workspace?')) return json({ result: { ok: true, launch_generation: 'launch', generation: 1, entries: [], truncated: false }, members: [], runtime: 'host' })
    if (url.endsWith('/permissions')) return json({ can_grant: true, reason: '', grants: [], mcp_tools: [], boards: [] })
    return json({})
  })
  vi.stubGlobal('fetch', vi.fn(async () => json([])))
})
afterEach(() => { invalidateChatTransport(); vi.unstubAllGlobals(); resetSessionRetentionForTest() })

/** One independent React tree in its own container — one "browser tab/window" sharing the same
 *  real localStorage and the same JS-realm zustand store (store sharing is fine: the thing under
 *  test, per-window tab state in useSessionTabs, is local to each hook instance regardless). */
function mountWindow(initial: string) {
  const container = document.createElement('div')
  document.body.appendChild(container)
  const nav: { go: (path: string) => void } = { go: () => {} }
  function Nav() { const navigate = useNavigate(); useEffect(() => { nav.go = navigate }, [navigate]); return null }
  const view = render(<MemoryRouter initialEntries={[initial]}><CommandPaletteProvider><Nav />
    <div style={{ display: 'flex', height: '100vh' }}><div style={{ flex: 1, minWidth: 0 }}><Routes><Route path="/sessions/:id" element={<SessionDetail />} /></Routes></div></div>
  </CommandPaletteProvider></MemoryRouter>, { container })
  return { view, go: (p: string) => nav.go(p), container }
}
function activeTabIdIn(container: HTMLElement): string | null {
  return container.querySelector<HTMLElement>('[role="tab"][aria-selected="true"]')?.getAttribute('data-tab-id') ?? null
}
function headerTitleIn(container: HTMLElement): string {
  return container.querySelector('[data-testid="session-header"]')?.textContent ?? ''
}

for (const [width, height] of [[390, 844], [1440, 900]] as const) {
  it(`an idle second window on Marketing, never touched again, does not clobber the first window's Main on its own, at ${width}px`, async () => {
    await page.viewport(width, height)
    // "Previous visit" state: A's saved tab layout has Marketing as the active tab.
    localStorage.setItem(KEY, JSON.stringify({
      active: 'session-chat:channel',
      tabs: [{ id: 'session-chat:channel', preview: false, view: { kind: 'session-chat', sessionId: 'channel', label: 'Marketing' } }],
      layout: { type: 'group', id: 'main', tabs: ['chat', 'session-chat:channel'], active: 'session-chat:channel' },
      focused: 'main', version: 2, mainClosed: false,
    }))

    const writes: string[] = []
    const originalSetItem = Storage.prototype.setItem
    const setItemSpy = vi.spyOn(Storage.prototype, 'setItem')
    setItemSpy.mockImplementation(function (this: Storage, k: string, v: string) { if (k === KEY) writes.push(`${performance.now().toFixed(1)}: ${JSON.parse(v).active}`); return originalSetItem.call(this, k, v) })

    // Window 2 opens A first, inherits Marketing (as a real second tab opened earlier would), and
    // is never interacted with again.
    const win2 = mountWindow('/sessions/sess-a')
    await within(win2.container).findByText('Marketing: review the campaign')
    expect(activeTabIdIn(win2.container)).toBe('session-chat:channel')

    // Window 1 opens A too, explicitly goes to Main, then leaves for B, then returns to A.
    const win1 = mountWindow('/sessions/sess-a')
    await within(win1.container).findByText('Marketing: review the campaign')
    const chatTab = win1.container.querySelector<HTMLButtonElement>('[data-tab-id="chat"]')
    await act(async () => { chatTab?.click() })
    expect(activeTabIdIn(win1.container)).toBe('chat')
    await act(async () => win1.go('/sessions/sess-b'))
    await within(win1.container).findByText('Workspace B main')
    await act(async () => win1.go('/sessions/sess-a'))

    expect(activeTabIdIn(win1.container)).toBe('chat')
    expect(headerTitleIn(win1.container)).toContain('Workspace A')
    expect(JSON.parse(localStorage.getItem(KEY) ?? '{}').active).toBe('chat')
    // Write order evidence for the report.
    console.error('BLG-836 write sequence:', writes.join(' | '))
    setItemSpy.mockRestore()
  })

  it(`a second window re-rendering while it still shows Marketing must not clobber window 1's explicit Main, at ${width}px`, async () => {
    await page.viewport(width, height)
    localStorage.setItem(KEY, JSON.stringify({
      active: 'session-chat:channel',
      tabs: [{ id: 'session-chat:channel', preview: false, view: { kind: 'session-chat', sessionId: 'channel', label: 'Marketing' } }],
      layout: { type: 'group', id: 'main', tabs: ['chat', 'session-chat:channel'], active: 'session-chat:channel' },
      focused: 'main', version: 2, mainClosed: false,
    }))
    const win2 = mountWindow('/sessions/sess-a')
    await within(win2.container).findByText('Marketing: review the campaign')

    const win1 = mountWindow('/sessions/sess-a')
    await within(win1.container).findByText('Marketing: review the campaign')
    const chatTab = win1.container.querySelector<HTMLButtonElement>('[data-tab-id="chat"]')
    await act(async () => { chatTab?.click() })
    await act(async () => win1.go('/sessions/sess-b'))
    await within(win1.container).findByText('Workspace B main')

    // Window 2 is still mounted on Marketing and does ANY state-changing render of its own — not a
    // user action on window 1's selection at all, just its own unrelated re-render path through
    // useSessionTabs' internals. We emulate "whatever eventually causes it to re-flush" by directly
    // re-selecting its OWN current tab (a no-op from the person's point of view, same value in, same
    // value out) — exactly the passive-resave shape of an unrelated unread-flag update.
    const win2ChannelTab = win2.container.querySelector<HTMLButtonElement>('[data-tab-id="session-chat:channel"]')
    await act(async () => { win2ChannelTab?.click() })

    await act(async () => win1.go('/sessions/sess-a'))

    // Window 1 explicitly chose Main; window 2's passive resave must not retarget it to Marketing.
    expect(activeTabIdIn(win1.container)).toBe('chat')
    expect(headerTitleIn(win1.container)).toContain('Workspace A')
    expect(headerTitleIn(win1.container)).not.toContain('Marketing')

    // The composer actually on screen must deliver to Main, not to the channel window 2 clobbered
    // toward — assert the captured outgoing session id, not just what is displayed.
    const box = within(win1.container).getByRole('textbox') as HTMLTextAreaElement
    send.mockClear()
    await act(async () => { fireEvent.change(box, { target: { value: 'probe' } }) })
    await act(async () => { fireEvent.keyDown(box, { key: 'Enter' }) })
    const outgoing = send.mock.calls.map(c => c[0] as { type?: string; session_id?: string }).find(m => m.type === 'agent_user_message')
    expect(outgoing?.session_id).toBe('sess-a')
  })

  it(`rapid A -> B -> A -> B -> A switching keeps window 1 on whatever it explicitly last chose, at ${width}px`, async () => {
    await page.viewport(width, height)
    localStorage.setItem(KEY, JSON.stringify({
      active: 'session-chat:channel',
      tabs: [{ id: 'session-chat:channel', preview: false, view: { kind: 'session-chat', sessionId: 'channel', label: 'Marketing' } }],
      layout: { type: 'group', id: 'main', tabs: ['chat', 'session-chat:channel'], active: 'session-chat:channel' },
      focused: 'main', version: 2, mainClosed: false,
    }))
    const win2 = mountWindow('/sessions/sess-a')
    await within(win2.container).findByText('Marketing: review the campaign')

    const win1 = mountWindow('/sessions/sess-a')
    await within(win1.container).findByText('Marketing: review the campaign')
    const chatTab = win1.container.querySelector<HTMLButtonElement>('[data-tab-id="chat"]')
    await act(async () => { chatTab?.click() })
    for (let i = 0; i < 2; i++) {
      await act(async () => win1.go('/sessions/sess-b'))
      await act(async () => win1.go('/sessions/sess-a'))
    }
    const win2ChannelTab = win2.container.querySelector<HTMLButtonElement>('[data-tab-id="session-chat:channel"]')
    await act(async () => { win2ChannelTab?.click() })
    await act(async () => win1.go('/sessions/sess-b'))
    await act(async () => win1.go('/sessions/sess-a'))

    expect(activeTabIdIn(win1.container)).toBe('chat')
  })

  it(`a reload after window 2's passive resave still lands on Main, at ${width}px`, async () => {
    await page.viewport(width, height)
    localStorage.setItem(KEY, JSON.stringify({
      active: 'session-chat:channel',
      tabs: [{ id: 'session-chat:channel', preview: false, view: { kind: 'session-chat', sessionId: 'channel', label: 'Marketing' } }],
      layout: { type: 'group', id: 'main', tabs: ['chat', 'session-chat:channel'], active: 'session-chat:channel' },
      focused: 'main', version: 2, mainClosed: false,
    }))
    const win2 = mountWindow('/sessions/sess-a')
    await within(win2.container).findByText('Marketing: review the campaign')
    const win1 = mountWindow('/sessions/sess-a')
    await within(win1.container).findByText('Marketing: review the campaign')
    const chatTab = win1.container.querySelector<HTMLButtonElement>('[data-tab-id="chat"]')
    await act(async () => { chatTab?.click() })
    await act(async () => win1.go('/sessions/sess-b'))
    const win2ChannelTab = win2.container.querySelector<HTMLButtonElement>('[data-tab-id="session-chat:channel"]')
    await act(async () => { win2ChannelTab?.click() })

    // A reload is just a fresh mount reading the same persisted key — window 2's passive resave
    // (adopted from disk, not re-asserted) must not have moved it back to Marketing.
    const reloaded = mountWindow('/sessions/sess-a')
    await within(reloaded.container).findByText('Main: ship the widget')
    expect(activeTabIdIn(reloaded.container)).toBe('chat')
  })

  it(`a channel removed from inventory falls back to Main even after the cross-window fix adopts it from disk, at ${width}px`, async () => {
    await page.viewport(width, height)
    // Disk genuinely still points at the now-removed channel — unlike the other cases here,
    // nothing else has an opinion to adopt, so the existing removed-channel fallback must still
    // run once inventory says "channel" no longer exists.
    localStorage.setItem(KEY, JSON.stringify({
      active: 'session-chat:channel',
      tabs: [{ id: 'session-chat:channel', preview: false, view: { kind: 'session-chat', sessionId: 'channel', label: 'Marketing' } }],
      layout: { type: 'group', id: 'main', tabs: ['chat', 'session-chat:channel'], active: 'session-chat:channel' },
      focused: 'main', version: 2, mainClosed: false,
    }))
    useSessionStore.setState({ sessions: useSessionStore.getState().sessions.filter(s => s.id !== 'channel'), inventoryComplete: true })
    const afterRemoval = mountWindow('/sessions/sess-a')
    await within(afterRemoval.container).findByText('Main: ship the widget')
    expect(activeTabIdIn(afterRemoval.container)).toBe('chat')
  })

  it(`a genuine new explicit selection in window 2 still persists — only a passive resave is held back, at ${width}px`, async () => {
    await page.viewport(width, height)
    // Seeded active stays "Marketing" and window 1 never touches it — isolating window 2's own
    // explicit change as the only thing that should be able to move the shared value.
    localStorage.setItem(KEY, JSON.stringify({
      active: 'session-chat:channel',
      tabs: [{ id: 'session-chat:channel', preview: false, view: { kind: 'session-chat', sessionId: 'channel', label: 'Marketing' } }],
      layout: { type: 'group', id: 'main', tabs: ['chat', 'session-chat:channel'], active: 'session-chat:channel' },
      focused: 'main', version: 2, mainClosed: false,
    }))
    const win2 = mountWindow('/sessions/sess-a')
    await within(win2.container).findByText('Marketing: review the campaign')
    const win1 = mountWindow('/sessions/sess-a')
    await within(win1.container).findByText('Marketing: review the campaign')
    await act(async () => win1.go('/sessions/sess-b'))

    // Window 2's user genuinely clicks to Main themselves — a real local selection (its own active
    // actually changes, from Marketing to Main), not an incidental resave, so it is allowed through.
    const win2ChatTab = win2.container.querySelector<HTMLButtonElement>('[data-tab-id="chat"]')
    await act(async () => { win2ChatTab?.click() })

    expect(JSON.parse(localStorage.getItem(KEY) ?? '{}').active).toBe('chat')
  })
}
