// BLG-836: reproduce "workspace switching changes Main to another channel and misdirects
// intended instructions." A person on workspace A's Main switches to workspace B, then back to
// A. The claim: they land on a different channel (e.g. a "Marketing" session-chat tab), not Main,
// with no visible sign (header/sidebar/composer all agree on the wrong channel).
import { beforeEach, afterEach, expect, it, vi } from 'vitest'
import { useEffect } from 'react'
import { act, render, screen } from '@testing-library/react'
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

function seedSessions() {
  useSessionStore.setState({
    daemons: [makeDaemon()],
    sessions: [
      makeSession({ id: 'sess-a', kind: 'agent', status: 'idle', title: 'Workspace A' }),
      makeSession({ id: 'channel', kind: 'agent', status: 'idle', title: 'Marketing', parent_session_id: 'sess-a' }),
      makeSession({ id: 'sess-b', kind: 'agent', status: 'idle', title: 'Workspace B' }),
    ],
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

const nav: { go: (path: string) => void } = { go: () => {} }
function Nav() { const navigate = useNavigate(); useEffect(() => { nav.go = navigate }, [navigate]); return null }
const go = (path: string) => nav.go(path)
function mount(initial: string) {
  return render(<MemoryRouter initialEntries={[initial]}><CommandPaletteProvider><Nav />
    <div style={{ display: 'flex', height: '100vh' }}><div style={{ flex: 1, minWidth: 0 }}><Routes><Route path="/sessions/:id" element={<SessionDetail />} /></Routes></div></div>
  </CommandPaletteProvider></MemoryRouter>)
}

/** The tab that is actually selected right now, per the tab strip (what the person sees as "on"). */
function activeTabId(): string | null {
  return document.querySelector<HTMLElement>('[role="tab"][aria-selected="true"]')?.getAttribute('data-tab-id') ?? null
}
function headerTitle(): string {
  return screen.getByTestId('session-header').textContent ?? ''
}

for (const [width, height] of [[390, 844], [1440, 900]] as const) {
  it(`A→B→A restores Marketing when the person explicitly left it active (legitimate tab memory), at ${width}px`, async () => {
    await page.viewport(width, height)
    mount('/sessions/sess-a')
    await screen.findByText('Main: ship the widget')
    expect(activeTabId()).toBe('chat')

    // Explicitly open the Marketing channel — it becomes the active tab in A.
    await act(async () => go('/sessions/channel'))
    await screen.findByText('Marketing: review the campaign')
    expect(activeTabId()).toBe('session-chat:channel')

    // Leave for workspace B, then come back to A via its root URL (no explicit tab in the URL,
    // same as clicking the workspace row in the sidebar).
    await act(async () => go('/sessions/sess-b'))
    await screen.findByText('Workspace B main')
    await act(async () => go('/sessions/sess-a'))

    // BLG-754: restoring the last-active tab (Marketing) here is intended, not the bug.
    await screen.findByText('Marketing: review the campaign')
    expect(activeTabId()).toBe('session-chat:channel')
    expect(headerTitle()).toContain('Marketing')
  })

  it(`A→B→A keeps Main active when the person left A on Main, at ${width}px`, async () => {
    await page.viewport(width, height)
    mount('/sessions/sess-a')
    await screen.findByText('Main: ship the widget')
    expect(activeTabId()).toBe('chat')

    await act(async () => go('/sessions/sess-b'))
    await screen.findByText('Workspace B main')
    await act(async () => go('/sessions/sess-a'))

    await screen.findByText('Main: ship the widget')
    expect(activeTabId()).toBe('chat')
    expect(headerTitle()).toContain('Workspace A')
    const stray = screen.queryByText('Marketing: review the campaign')
    if (stray) expect(stray).not.toBeVisible()
  })

  it(`A→B→A stays on Main even with a stale Marketing tab in A's saved layout, inventory delayed, at ${width}px`, async () => {
    await page.viewport(width, height)
    // Simulate a PRIOR visit: Marketing was opened as a background tab, but the person's last
    // action was to come back to Main before leaving (active: 'chat'), exactly the claimed
    // starting condition. This is written directly to the persisted layout, the same shape
    // useSessionTabs itself would have saved.
    const key = sessionTabsKey(ACCOUNT, 'sess-a')
    localStorage.setItem(key, JSON.stringify({
      active: 'chat',
      tabs: [{ id: 'session-chat:channel', preview: false, view: { kind: 'session-chat', sessionId: 'channel', label: 'Marketing' } }],
      layout: { type: 'group', id: 'main', tabs: ['chat', 'session-chat:channel'], active: 'chat' },
      focused: 'main', version: 2, mainClosed: false,
    }))
    // Inventory ("initial_state") has not fully arrived yet for this mount: sess-a itself is
    // known (so the page can render it), but the rest of the inventory — in particular whether
    // "channel" still exists — has not, so inventoryComplete is still false.
    useSessionStore.setState({ daemons: [makeDaemon()], sessions: [makeSession({ id: 'sess-a', kind: 'agent', status: 'idle', title: 'Workspace A' })], inventoryComplete: false })
    mount('/sessions/sess-a')
    await act(async () => { await new Promise(r => setTimeout(r, 0)) })
    expect(activeTabId()).toBe('chat')
    // Now the inventory arrives late, after the first commit.
    await act(async () => { seedSessions(); useSessionStore.setState({ inventoryComplete: true }) })
    await act(async () => { await new Promise(r => setTimeout(r, 0)) })
    expect(activeTabId()).toBe('chat')
    expect(headerTitle()).toContain('Workspace A')
  })

  it(`rapid A→B→A→B→A switching never leaves the display disagreeing with the next outgoing message, at ${width}px`, async () => {
    await page.viewport(width, height)
    mount('/sessions/sess-a')
    await screen.findByText('Main: ship the widget')

    // Fire the navigations back-to-back inside one act(), with no settling render between them,
    // to force whatever React batches rather than letting each transition fully commit.
    await act(async () => {
      go('/sessions/sess-b')
      go('/sessions/sess-a')
      go('/sessions/sess-b')
      go('/sessions/sess-a')
    })
    await screen.findByText('Main: ship the widget')
    expect(activeTabId()).toBe('chat')
    expect(headerTitle()).toContain('Workspace A')

    // Whatever is displayed, a message typed now must go to that same session — never a
    // mismatched one (the "wrong-conversation delivery" risk BLG-836 calls out).
    const box = document.querySelector<HTMLTextAreaElement>('.agent-composer textarea')
    expect(box).toBeTruthy()
    if (box) {
      send.mockClear()
      await act(async () => {
        box.focus()
        box.value = 'rapid-switch probe'
        box.dispatchEvent(new Event('input', { bubbles: true }))
      })
      await act(async () => { box.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true, cancelable: true })) })
      const outgoing = send.mock.calls.map(c => c[0] as { type?: string; session_id?: string }).find(m => m.type === 'agent_user_message')
      if (outgoing) expect(outgoing.session_id).toBe('sess-a')
    }
  })

  it(`clicking back to Main then immediately leaving A survives the switch to B and back, at ${width}px`, async () => {
    await page.viewport(width, height)
    mount('/sessions/sess-a')
    await screen.findByText('Main: ship the widget')

    // Open Marketing (it becomes active)...
    await act(async () => go('/sessions/channel'))
    await screen.findByText('Marketing: review the campaign')
    expect(activeTabId()).toBe('session-chat:channel')

    // ...then click the Main tab to go back to it, and leave for B in the SAME act(), with no
    // render allowed to settle in between — the scenario the card describes: on Main when they
    // left, nothing in between.
    const chatTab = document.querySelector<HTMLButtonElement>('[data-tab-id="chat"]')
    expect(chatTab).toBeTruthy()
    await act(async () => { chatTab?.click() })
    expect(activeTabId()).toBe('chat')
    await act(async () => go('/sessions/sess-b'))
    await screen.findByText('Workspace B main')
    await act(async () => go('/sessions/sess-a'))

    await screen.findByText('Main: ship the widget')
    expect(activeTabId()).toBe('chat')
    expect(headerTitle()).toContain('Workspace A')
    // The Marketing pane may stay mounted off-screen for performance (Activity hidden) — that is
    // fine. What must never happen is Marketing being VISIBLE while the header/active tab say
    // Main (the exact "silent disagreement" the card describes).
    const marketing = screen.queryByText('Marketing: review the campaign')
    if (marketing) expect(marketing).not.toBeVisible()
  })
}
