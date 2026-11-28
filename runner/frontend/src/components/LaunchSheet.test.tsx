import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { render, screen, fireEvent, waitFor, within, act } from '@testing-library/react'
import { MemoryRouter, Routes, Route } from 'react-router-dom'
import { makeSession } from '../test/fixtures'
import LaunchSheet from './LaunchSheet'
import { useSessionStore } from '../hooks/useSessionStore'
import { coreOrigin } from '../authClient'
import { ACK_AGENT, AGENT_NO_PROMPTS, NO_DAEMON_REASON } from '../lib/runtimes'
import { clearLaunchCache, fetchRepos, fetchDaemons, fetchCluster, fetchCreds, launchClock } from '../lib/launchCache'



function buildFetchMock(
  captureBody: { value?: Record<string, unknown> },
  opts?: {
    sessionBoards?: { configured: boolean; boards: { id: string; name: string }[] } | 'fail'
    launchOptions?: Record<string, unknown>
    daemon?: Record<string, unknown>
    clusterStatus?: Record<string, unknown>
    // daemons: [] models "no workstation daemon connected at all".
    daemons?: Record<string, unknown>[]
    // myCreds: the /api/me/credentials answer. 'fail' models a fetch that
    // never resolves usefully — the UI must treat that as "unknown".
    myCreds?: Record<string, unknown> | 'fail'
    // models: the GET /api/models/claude answer; 'fail' = a 500. Omitted, the
    // catch-all below answers {} — unusable, so the built-in list is shown.
    models?: Record<string, unknown> | 'fail'
    // modelsByEngine: GET /api/models/<engine> answers for other engines.
    modelsByEngine?: Record<string, Record<string, unknown>>
    // modelRequests: collects every GET /api/models/… path (+ query) asked.
    modelRequests?: string[]
    // extraRepos: appended to the default /api/repos list (e.g. local-only
    // folders with or without a known GitHub remote).
    extraRepos?: Record<string, unknown>[]
    // reposStaleAt: /api/repos's stale_at — a provider list failed to refresh.
    reposStaleAt?: string
    // noRepos: /api/repos answers an empty list (nothing checked out, no provider).
    noRepos?: boolean
    // mcpConnections / mcpTools: the runner's MCP connection list and (for connection c1) its tools.
    mcpConnections?: Record<string, unknown>[]
    mcpTools?: Record<string, unknown>[]
  },
) {
  return vi.fn((url: string, init?: RequestInit) => {
    if (url.startsWith('/api/runner/launch-options?')) {
      if (opts?.launchOptions) return Promise.resolve({ ok: true, json: async () => opts.launchOptions })
      const target = new URL(url, 'https://example.com').searchParams
      const runtime = target.get('runtime')
      const selected = (opts?.daemons ?? [{ id: 'd1', ...opts?.daemon }]).find(d => d.id === target.get('daemon_id'))
      let ids = runtime === 'cluster'
        ? [...new Set([...(opts?.clusterStatus?.available_engines as string[] ?? ['claude', 'codex', 'hermes']), ...(opts?.myCreds !== 'fail' ? opts?.myCreds?.engines as string[] ?? [] : [])])]
        : selected?.available_engines as string[] ?? ['claude', 'codex', 'hermes', 'openclaw']
      if (runtime === 'docker' && target.get('kind') === 'agent' && selected?.sandbox_claude_credential !== undefined) ids = selected.sandbox_claude_credential ? [...new Set(['claude', ...ids])] : ids.filter(id => id !== 'claude')
      return Promise.resolve({ ok: true, json: () => Promise.resolve({ runtime, state: 'known', engines: ids.map(id => ({ id, name: { claude: 'Claude', codex: 'Codex', hermes: 'Hermes', openclaw: 'OpenClaw' }[id] ?? id, restricted: id === 'claude' || id === 'codex' && (runtime === 'cluster' || selected?.codex_restricted === true) })) }) })
    }
    if (url === '/api/session-boards') {
      return Promise.resolve({ ok: opts?.sessionBoards !== 'fail', json: async () => opts?.sessionBoards ?? { configured: false, boards: [] } })
    }
    if (url === '/api/mcp/connections') {
      return Promise.resolve({ ok: true, json: () => Promise.resolve({ connections: opts?.mcpConnections ?? [] }) })
    }
    if (url === '/api/mcp/connections/c1/tools') {
      return Promise.resolve({ ok: true, json: () => Promise.resolve({ tools: opts?.mcpTools ?? [] }) })
    }
    // modelsByEngine keys: "<engine>?daemon_id=<id>" for one daemon's answer,
    // or just "<engine>" for any daemon (and none).
    const modelsPath = url.startsWith('/api/models/') ? url.slice('/api/models/'.length) : undefined
    if (modelsPath !== undefined) opts?.modelRequests?.push(modelsPath)
    const engineModels = modelsPath !== undefined
      ? (opts?.modelsByEngine?.[modelsPath] ?? opts?.modelsByEngine?.[modelsPath.split('?')[0]])
      : undefined
    if (engineModels) {
      return Promise.resolve({ ok: true, json: () => Promise.resolve(engineModels) })
    }
    if (modelsPath?.split('?')[0] === 'claude' && opts?.models !== undefined) {
      if (opts.models === 'fail') {
        return Promise.resolve({ ok: false, status: 500, json: () => Promise.resolve({}) })
      }
      return Promise.resolve({ ok: true, json: () => Promise.resolve(opts.models) })
    }
    if (url === '/api/repos') {
      return Promise.resolve({
        ok: true,
        json: () =>
          Promise.resolve({
            repos: [
              ...(opts?.noRepos ? [] : [{
                name: 'myrepo',
                full_name: 'org/myrepo',
                // already checked out on the daemon — gives us "Launch Session" button text
                checked_out: ['workstation'],
              }]),
              ...(opts?.extraRepos ?? []),
            ],
            stale_at: opts?.reposStaleAt ?? null,
          }),
      })
    }
    if (url === '/api/daemons') {
      return Promise.resolve({
        ok: true,
        json: () =>
          Promise.resolve(opts?.daemons ?? [
            {
              id: 'd1',
              name: 'workstation',
              mode: 'local',
              repos_root: '/repos',
              status: 'connected',
              // The common case since Task 1: the daemon can run sessions in
              // its sandbox container, so Local sandbox is the default.
              sandbox_available: true,
              ...opts?.daemon,
            },
          ]),
      })
    }
    if (url === '/api/cluster/status') {
      return Promise.resolve({
        ok: true,
        json: () => Promise.resolve(opts?.clusterStatus ?? { configured: false, available_engines: [] }),
      })
    }
    if (url === '/api/me/credentials') {
      if (opts?.myCreds === 'fail') return Promise.reject(new Error('boom'))
      return Promise.resolve({
        ok: true,
        json: () => Promise.resolve(opts?.myCreds ?? { engines: [], git: false, unavailable: true }),
      })
    }
    if (url === '/api/sessions') {
      if (init?.body) captureBody.value = JSON.parse(init.body as string)
      return Promise.resolve({
        ok: true,
        json: () => Promise.resolve({ session_id: 'new-sess' }),
        text: () => Promise.resolve(''),
      })
    }
    return Promise.resolve({ ok: true, json: () => Promise.resolve({}) })
  })
}

// jsdom in this vitest setup doesn't provide a real localStorage — a minimal
// in-memory stand-in is enough to exercise the persistence logic under test.
function makeMemoryStorage(): Storage {
  const store = new Map<string, string>()
  return {
    getItem: (k: string) => (store.has(k) ? store.get(k)! : null),
    setItem: (k: string, v: string) => void store.set(k, v),
    removeItem: (k: string) => void store.delete(k),
    clear: () => void store.clear(),
    key: (i: number) => Array.from(store.keys())[i] ?? null,
    get length() { return store.size },
  }
}

// An affirmative fixture for future enabled-cluster UI; production status is OFF.
const CLUSTER_ON = { configured: true, available_engines: ['claude'], git_configured: false, workspace_capabilities: { manifest_version: 2, shell_version: 1, cluster: true } }

// What the sheet last knew lives in module memory (lib/launchCache): every
// test below starts cold unless it primes the cache itself.
beforeEach(() => clearLaunchCache())

describe('LaunchSheet', () => {
  let captureBody: { value?: Record<string, unknown> }

  beforeEach(() => {
    captureBody = {}
    vi.stubGlobal('fetch', buildFetchMock(captureBody))
    useSessionStore.setState({
      pendingSessionIds: {},
      failedSessions: {},
    })
    vi.stubGlobal('localStorage', makeMemoryStorage())
  })

  afterEach(() => {
    vi.unstubAllGlobals()
  })

  async function renderAndWaitForLoad() {
    render(
      <MemoryRouter>
        <LaunchSheet open={true} onClose={vi.fn()} />
      </MemoryRouter>,
    )
    // Wait for repos/daemons/cluster status to land.
    await screen.findByText('Repository')
    await waitFor(() => expect(screen.queryByText('Checking available engines…')).not.toBeInTheDocument())
  }

  async function selectRepoAndSubmit(typedName?: string) {
    fireEvent.click(screen.getByText('myrepo'))
    if (typedName !== undefined) {
      const nameInput = screen.getByTestId('launch-session-name')
      fireEvent.change(nameInput, { target: { value: typedName } })
    }
    await waitFor(() => expect(screen.getByText('Launch Workspace')).not.toBeDisabled())
    fireEvent.click(screen.getByText('Launch Workspace'))
  }

  it.each([
    ['{"error":"Choose another runtime."}', 'Choose another runtime.', false],
    ['{"error":"cluster Codex needs a dedicated login to renew its access."}', 'cluster Codex needs a dedicated login to renew its access.', true],
    ['Service unavailable', 'Service unavailable', false],
  ])('renders launch error sentences: %s', async (body, sentence, reconnect) => {
    const original = buildFetchMock(captureBody)
    vi.stubGlobal('fetch', vi.fn((url: string, init?: RequestInit) => url === '/api/sessions'
      ? Promise.resolve(new Response(body, { status: 400 })) : original(url, init)))
    await renderAndWaitForLoad()
    await selectRepoAndSubmit()
    expect(await screen.findByText(`Failed to launch workspace: ${sentence}`)).toBeInTheDocument()
    const link = screen.queryByRole('link', { name: 'Reconnect in Settings' })
    if (reconnect) expect(link).toHaveAttribute('href', `${coreOrigin()}/settings#managed-connections`)
    else expect(link).not.toBeInTheDocument()
  })

  it('keeps and rechecks workspace repositories when changing desktop runtimes (#316)', async () => {
    const original = buildFetchMock(captureBody, { daemon: { discovery_version: 1, workspace_capabilities: { manifest_version: 2, linux_host: true, sandbox: true } } })
    const repository = { name: 'project', path: 'project', source_identity: 'source-project', kind: 'repository' }
    const previews: string[] = []
    vi.stubGlobal('fetch', vi.fn((url: string, init?: RequestInit) => {
      if (url.startsWith('/api/workspace/discovery?')) return Promise.resolve(new Response(JSON.stringify({ ok: true, page: { root_identity: 'root', root: { ...repository, path: '.', name: 'Repositories', kind: 'directory' }, entries: [repository] } })))
      if (url === '/api/workspace/preview') {
        const body = JSON.parse(String(init?.body))
        previews.push(body.runtime)
        return Promise.resolve(new Response(JSON.stringify({ ok: true, selection: body.selection, members: [{ name: 'project' }] })))
      }
      return original(url, init)
    }))
    await renderAndWaitForLoad()
    fireEvent.click(await screen.findByRole('checkbox', { name: /project.*Git repository/ }))
    await screen.findByRole('button', { name: 'Remove project' })
    fireEvent.click(screen.getByTestId('runtime-daemon'))
    await waitFor(() => expect(previews).toEqual(['sandbox', 'host']))
    expect(screen.getByRole('checkbox', { name: /project.*Git repository/ })).toBeChecked()
    fireEvent.click(screen.getByTestId('agent-ack'))
    fireEvent.click(screen.getByRole('button', { name: /Launch/ }))
    await waitFor(() => expect(captureBody.value?.selection).toMatchObject({ members: [{ path: 'project' }] }))
  })

  it('initializes Git on the host Create & Launch path', async () => {
    vi.stubGlobal('fetch', buildFetchMock(captureBody, { daemon: {
      sandbox_available: false, discovery_version: 1,
      workspace_capabilities: { manifest_version: 2, linux_host: true },
    } }))
    await renderAndWaitForLoad()
    fireEvent.click(screen.getByRole('button', { name: 'New repository' }))
    fireEvent.click(screen.getByTestId('new-folder-option'))
    fireEvent.change(screen.getByPlaceholderText('Folder name...'), { target: { value: 'new-project' } })
    fireEvent.click(screen.getByTestId('agent-ack'))
    const create = screen.getByRole('button', { name: 'Create & Launch →' })
    await waitFor(() => expect(create).not.toBeDisabled())
    fireEvent.click(create)
    await waitFor(() => expect(captureBody.value).toMatchObject({
      runtime: 'daemon', repo: 'new-project', new_repo: true, initialize_git: true,
    }))
  })

  // #25: a discovery_version 1 daemon whose host runtime isn't enabled on
  // its platform (macOS host containment, still off) never produces the
  // fresh source reference the server requires to reopen a repo it already
  // has. Offering "myrepo" (checked_out: ['workstation']) from the legacy
  // list let a person pick a choice the server always rejected with 409.
  it('hides repos already on this machine when its host runtime is disabled (#25)', async () => {
    vi.stubGlobal('fetch', buildFetchMock(captureBody, { daemon: {
      discovery_version: 1,
      // No linux_host/macos_host: the platform's host runtime is disabled,
      // same shape as a macOS daemon today (MacOSHostWorkspaceEnabled = false).
      workspace_capabilities: { manifest_version: 2 },
    } }))
    await renderAndWaitForLoad()
    expect(screen.queryByText('myrepo')).not.toBeInTheDocument()
    expect(screen.getByTestId('legacy-repo-hidden-note')).toHaveTextContent(
      "A repository already on workstation can't be reopened here yet — use New repository to reuse the folder, or type owner/name to clone.",
    )
  })

  // The same gate must not hide a repo that still needs a named clone onto
  // this daemon — selecting it sets `clone: true`, which satisfies the
  // server's check on its own, so it stays offered and launchable.
  it('still offers a not-yet-cloned repo under the same gate (#25)', async () => {
    vi.stubGlobal('fetch', buildFetchMock(captureBody, {
      daemon: {
        sandbox_available: false,
        discovery_version: 1,
        clone_from: true,
        workspace_capabilities: { manifest_version: 2 },
      },
      extraRepos: [{ name: 'otherrepo', full_name: 'org/otherrepo', provider: 'gitlab', checked_out: [] }],
    }))
    await renderAndWaitForLoad()
    expect(screen.queryByText('myrepo')).not.toBeInTheDocument()
    fireEvent.click(screen.getByText('otherrepo'))
    fireEvent.click(screen.getByTestId('agent-ack'))
    const launch = screen.getByRole('button', { name: /Launch|Clone/ })
    await waitFor(() => expect(launch).not.toBeDisabled())
    fireEvent.click(launch)
    await waitFor(() => expect(captureBody.value).toMatchObject({ repo: 'org/otherrepo', clone: true }))
  })

  // Backs the hidden-repos note's "use New repository to reuse the folder"
  // advice: new_repo bypasses the same server gate (api.go's
  // DiscoveryVersion==1 check only fires when NoRepo/NewRepo/Clone/workspace
  // are all unset) and the daemon's NewRepo branch is os.MkdirAll, which
  // succeeds — and reuses the directory — whether or not it already exists
  // (runner/internal/daemon/manager.go). Typing the hidden repo's own folder
  // name under New repository must still launch it.
  it('reuses an existing folder through New repository under the same gate (#25)', async () => {
    vi.stubGlobal('fetch', buildFetchMock(captureBody, { daemon: {
      sandbox_available: false,
      discovery_version: 1,
      workspace_capabilities: { manifest_version: 2 },
    } }))
    await renderAndWaitForLoad()
    expect(screen.queryByText('myrepo')).not.toBeInTheDocument()
    fireEvent.change(screen.getByPlaceholderText('Search repos, or owner/name or a URL...'), { target: { value: 'myrepo' } })
    fireEvent.click(screen.getByTestId('new-folder-option'))
    fireEvent.click(screen.getByTestId('agent-ack'))
    const create = screen.getByRole('button', { name: 'Create & Launch →' })
    await waitFor(() => expect(create).not.toBeDisabled())
    fireEvent.click(create)
    await waitFor(() => expect(captureBody.value).toMatchObject({
      runtime: 'daemon', repo: 'myrepo', new_repo: true,
    }))
  })

  it('uses the sole discovered Codex engine without exposing an engine selector', async () => {
    vi.stubGlobal('fetch', buildFetchMock(captureBody, { launchOptions: { state: 'known', engines: [{ id: 'codex', name: 'Codex', restricted: true }] } }))
    await renderAndWaitForLoad()
    expect(screen.queryByTestId('engine-claude')).not.toBeInTheDocument()
    expect(screen.queryByTestId('engine-codex')).not.toBeInTheDocument()
    await selectRepoAndSubmit()
    await waitFor(() => expect(captureBody.value?.engine).toBe('codex'))
  })

  it('offers a newly registered engine using its discovered label', async () => {
    vi.stubGlobal('fetch', buildFetchMock(captureBody, { launchOptions: { state: 'known', engines: [
      { id: 'codex', name: 'Codex', restricted: true }, { id: 'fixture-engine', name: 'Future Engine', restricted: true },
    ] } }))
    await renderAndWaitForLoad()
    expect(screen.queryByTestId('engine-claude')).not.toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: 'Future Engine' }))
    await selectRepoAndSubmit()
    await waitFor(() => expect(captureBody.value?.engine).toBe('fixture-engine'))
  })

  it('blocks unknown discovery with an explicit retry instead of offering default engines', async () => {
    vi.stubGlobal('fetch', buildFetchMock(captureBody, { launchOptions: { state: 'unknown', engines: [], error: 'Credential service unavailable' } }))
    await renderAndWaitForLoad()
    expect(screen.getByText('Credential service unavailable')).toBeInTheDocument()
    expect(screen.getByRole('button', { name: 'Retry engines' })).toBeInTheDocument()
    expect(screen.queryByTestId('engine-claude')).not.toBeInTheDocument()
    expect(screen.getByRole('button', { name: /Launch/ })).toBeDisabled()
  })

  // Card #143: the default name is the repository's (no made-up names), "Session" without one.
  it('without a repository the name is "Session"; picking a repo fills it with the repository\'s name', async () => {
    await renderAndWaitForLoad()
    expect(screen.getByTestId('launch-session-name')).toHaveValue('Workspace')
    fireEvent.click(screen.getByText('myrepo'))
    expect(screen.getByTestId('launch-session-name')).toHaveValue('myrepo')
  })

  it('uses the repository\'s name as title when the name is left as it was', async () => {
    await renderAndWaitForLoad()
    await selectRepoAndSubmit()
    await waitFor(() => expect(captureBody.value).toBeDefined())
    expect(captureBody.value!.title).toBe('myrepo')
  })

  it('the name follows a change of repository until the person types their own; then theirs sticks', async () => {
    vi.stubGlobal('fetch', buildFetchMock(captureBody, { extraRepos: [{ name: 'other', full_name: 'org/other', checked_out: ['workstation'] }] }))
    await renderAndWaitForLoad()
    const input = screen.getByTestId('launch-session-name')
    fireEvent.click(screen.getByText('myrepo'))
    expect(input).toHaveValue('myrepo')
    fireEvent.click(screen.getByText('other'))
    expect(input).toHaveValue('other')
    fireEvent.change(input, { target: { value: 'My own name' } })
    fireEvent.click(screen.getByText('myrepo'))
    expect(input).toHaveValue('My own name')
    await waitFor(() => expect(screen.getByText('Launch Workspace')).not.toBeDisabled())
    fireEvent.click(screen.getByText('Launch Workspace'))
    await waitFor(() => expect(captureBody.value?.title).toBe('My own name'))
  })

  it('numbers the name past running sessions that already have it', async () => {
    useSessionStore.setState({ sessions: [
      makeSession({ id: 'a', title: 'myrepo', status: 'running' }),
      makeSession({ id: 'b', title: 'myrepo 2', status: 'idle' }),
      makeSession({ id: 'c', title: 'myrepo 3', status: 'ended', ended_at: new Date().toISOString() }),
    ] })
    await renderAndWaitForLoad()
    fireEvent.click(screen.getByText('myrepo'))
    expect(screen.getByTestId('launch-session-name')).toHaveValue('myrepo 3')
  })

  it('uses the typed name as title when the user provides one', async () => {
    await renderAndWaitForLoad()
    await selectRepoAndSubmit('Night Shift')
    await waitFor(() => expect(captureBody.value).toBeDefined())
    expect(captureBody.value!.title).toBe('Night Shift')
  })

  it('trims whitespace from the typed name', async () => {
    await renderAndWaitForLoad()
    await selectRepoAndSubmit('  Deep Refactor  ')
    await waitFor(() => expect(captureBody.value).toBeDefined())
    expect(captureBody.value!.title).toBe('Deep Refactor')
  })

  it('2xx create whose JSON lacks session_id surfaces an error without navigating or pending', async () => {
    const mockAddPendingSession = vi.fn()
    useSessionStore.setState({ addPendingSession: mockAddPendingSession })

    // Override the sessions endpoint to return 200 with no session_id.
    vi.stubGlobal(
      'fetch',
      vi.fn((url: string) => {
        if (url === '/api/repos') {
          return Promise.resolve({
            ok: true,
            json: () =>
              Promise.resolve({
                repos: [{ name: 'myrepo', full_name: 'org/myrepo', checked_out: ['workstation'] }],
              }),
          })
        }
        if (url.startsWith('/api/runner/launch-options?')) return Promise.resolve({ ok: true, json: async () => ({ state: 'known', engines: [{ id: 'claude', name: 'Claude', restricted: true }] }) })
        if (url === '/api/daemons') {
          return Promise.resolve({
            ok: true,
            json: () =>
              Promise.resolve([
                { id: 'd1', name: 'workstation', mode: 'local', repos_root: '/repos', status: 'connected', sandbox_available: true },
              ]),
          })
        }
        if (url === '/api/sessions') {
          return Promise.resolve({
            ok: true,
            // session_id intentionally absent
            json: () => Promise.resolve({}),
            text: () => Promise.resolve(''),
          })
        }
        return Promise.resolve({ ok: true, json: () => Promise.resolve({}) })
      }),
    )

    render(
      <MemoryRouter initialEntries={['/']}>
        <Routes>
          <Route path="/" element={<LaunchSheet open={true} onClose={vi.fn()} />} />
          <Route path="/sessions/:id" element={<div data-testid="session-page">Session Page</div>} />
        </Routes>
      </MemoryRouter>,
    )

    await screen.findByText('Repository')
    await waitFor(() => expect(screen.queryByText('Checking available engines…')).not.toBeInTheDocument())
    fireEvent.click(screen.getByText('myrepo'))
    await waitFor(() => expect(screen.getByText('Launch Workspace')).not.toBeDisabled())
    fireEvent.click(screen.getByText('Launch Workspace'))

    await waitFor(() => expect(screen.getByText(/Failed to launch workspace/)).toBeInTheDocument())
    expect(screen.queryByTestId('session-page')).not.toBeInTheDocument()
    expect(mockAddPendingSession).not.toHaveBeenCalled()
  })

  it('remembers the picked engine across launches (localStorage)', async () => {
    await renderAndWaitForLoad()
    fireEvent.click(await screen.findByTestId('engine-codex'))
    await selectRepoAndSubmit()
    await waitFor(() => expect(captureBody.value).toBeDefined())
    expect(captureBody.value!.engine).toBe('codex')
    expect(localStorage.getItem('blerg.launch.engine')).toBe('codex')
  })

  it('defaults the engine picker from a previously saved choice', async () => {
    localStorage.setItem('blerg.launch.engine', 'hermes')
    await renderAndWaitForLoad()
    await selectRepoAndSubmit()
    await waitFor(() => expect(captureBody.value).toBeDefined())
    expect(captureBody.value!.engine).toBe('hermes')
  })

  it('ignores a bogus saved engine value and falls back to claude', async () => {
    localStorage.setItem('blerg.launch.engine', 'not-a-real-engine')
    await renderAndWaitForLoad()
    await selectRepoAndSubmit()
    await waitFor(() => expect(captureBody.value).toBeDefined())
    expect(captureBody.value!.engine).toBeUndefined() // undefined = claude, the default
  })

  it('calls addPendingSession, closes the sheet, and navigates to the new session on 202', async () => {
    const mockAddPendingSession = vi.fn()
    useSessionStore.setState({ addPendingSession: mockAddPendingSession })
    const mockOnClose = vi.fn()

    render(
      <MemoryRouter initialEntries={['/']}>
        <Routes>
          <Route path="/" element={<LaunchSheet open={true} onClose={mockOnClose} />} />
          <Route path="/sessions/:id" element={<div data-testid="session-page">Session Page</div>} />
        </Routes>
      </MemoryRouter>,
    )

    await screen.findByText('Repository')
    await waitFor(() => expect(screen.queryByText('Checking available engines…')).not.toBeInTheDocument())
    fireEvent.click(screen.getByText('myrepo'))
    await waitFor(() => expect(screen.getByText('Launch Workspace')).not.toBeDisabled())
    fireEvent.click(screen.getByText('Launch Workspace'))

    await waitFor(() => expect(mockAddPendingSession).toHaveBeenCalledWith('new-sess'))
    expect(await screen.findByTestId('session-page')).toBeInTheDocument()
    expect(mockOnClose).toHaveBeenCalled()
  })
})

// ─── the Run column: defaults ────────────────────────────────────────────────

describe('LaunchSheet — Run column defaults', () => {
  let captureBody: { value?: Record<string, unknown> }

  beforeEach(() => {
    captureBody = {}
    useSessionStore.setState({ pendingSessionIds: {}, failedSessions: {} })
    vi.stubGlobal('localStorage', makeMemoryStorage())
  })

  afterEach(() => {
    vi.unstubAllGlobals()
  })

  async function renderSheet(opts?: Parameters<typeof buildFetchMock>[1]) {
    vi.stubGlobal('fetch', buildFetchMock(captureBody, opts))
    render(
      <MemoryRouter>
        <LaunchSheet open={true} onClose={vi.fn()} />
      </MemoryRouter>,
    )
    await screen.findByText('Repository')
    await waitFor(() => expect(screen.queryByText('Checking available engines…')).not.toBeInTheDocument())
  }

  it('defaults to the cluster pod and an agent session when cluster is configured, even with a daemon connected', async () => {
    await renderSheet({ clusterStatus: CLUSTER_ON })
    expect(screen.getByTestId('runtime-cluster')).toHaveAttribute('aria-checked', 'true')
    expect(screen.getByTestId('runtime-docker')).toHaveAttribute('aria-checked', 'false')
    expect(screen.queryByTestId('kind-agent')).not.toBeInTheDocument()
    // A cluster pod is throwaway — no acknowledgement to read.
    expect(screen.queryByTestId('agent-ack')).not.toBeInTheDocument()
  })

  it('defaults to the local sandbox when there is no cluster but the daemon has a sandbox image', async () => {
    await renderSheet()
    expect(screen.getByTestId('runtime-docker')).toHaveAttribute('aria-checked', 'true')
    expect(screen.queryByTestId('kind-agent')).not.toBeInTheDocument()
    expect(screen.queryByTestId('agent-ack')).not.toBeInTheDocument()
  })

  it('falls back to this machine only when nothing else can run the session, and then demands the acknowledgement', async () => {
    await renderSheet({ daemon: { sandbox_available: false } })
    expect(screen.getByTestId('runtime-daemon')).toHaveAttribute('aria-checked', 'true')
    fireEvent.click(screen.getByText('myrepo'))
    expect(screen.getByLabelText(ACK_AGENT)).toBeInTheDocument()
    expect(screen.getByText(/Launch/).closest('button')).toBeDisabled()
    fireEvent.click(screen.getByTestId('agent-ack'))
    await waitFor(() => expect(screen.getByText(/Launch/).closest('button')).not.toBeDisabled())
  })

  it('keeps a runtime the user picked when the engine changes', async () => {
    await renderSheet({ clusterStatus: CLUSTER_ON })
    fireEvent.click(screen.getByTestId('runtime-daemon'))
    fireEvent.click(await screen.findByTestId('engine-codex'))
    expect(screen.getByTestId('runtime-daemon')).toHaveAttribute('aria-checked', 'true')
  })

  it('keeps runtime choices visible and uses disclosures for optional explanations', async () => {
    await renderSheet()
    expect(screen.getByTestId('runtime-docker')).toBeVisible()
    expect(screen.getByText('Sandbox details').closest('details')).not.toHaveAttribute('open')
    expect(screen.queryByText('Advanced')).not.toBeInTheDocument()
  })

  it('offers no daemon picker when there is only one daemon', async () => {
    await renderSheet()
    expect(screen.queryByTestId('daemon-picker')).not.toBeInTheDocument()
    expect(screen.getByTestId('daemon-single')).toHaveTextContent('on workstation')
  })

  it('offers a daemon picker when more than one daemon is connected', async () => {
    await renderSheet({
      daemons: [
        { id: 'd1', name: 'alpha', mode: 'local', repos_root: '/repos', status: 'connected', sandbox_available: true },
        { id: 'd2', name: 'beta', mode: 'local', repos_root: '/repos', status: 'connected', sandbox_available: true },
      ],
    })
    expect(screen.getByTestId('daemon-picker')).toBeInTheDocument()
    fireEvent.click(screen.getByTestId('daemon-d2'))
    expect(screen.getByTestId('daemon-d2')).toHaveAttribute('aria-checked', 'true')
  })

  // At phone width the three columns stack, and the stack must not put a
  // greyed-out Launch above the acknowledgement that greys it out. jsdom
  // applies no stylesheet, so the CSS `order` values are mirrored onto
  // data-phone-order (see LaunchSheet.css's max-width:899px block).
  it('stacks Repository → Run → Details at phone width, with Launch last', async () => {
    await renderSheet()
    const order = (testid: string) =>
      Number(screen.getByTestId(testid).getAttribute('data-phone-order'))
    expect(order('launch-col-repo')).toBe(1)
    expect(order('launch-col-run')).toBe(2)
    expect(order('launch-col-config')).toBe(3)
    // The submit button lives in the footer, which follows every column.
    const footer = screen.getByTestId('launch-footer')
    expect(footer).toContainElement(screen.getByText(/Launch/).closest('button'))
    expect(screen.getByTestId('launch-col-config')).not.toContainElement(footer)
  })

  // The acknowledgement is the cause of a disabled Launch, so it sits in the
  // footer next to the button (not at the foot of the Run column).
  it('puts the acknowledgement in the footer above Launch, only on the unsandboxed runtime', async () => {
    await renderSheet()
    const footer = screen.getByTestId('launch-footer')
    expect(within(footer).queryByTestId('agent-ack')).not.toBeInTheDocument()
    fireEvent.click(screen.getByTestId('runtime-daemon'))
    const ack = within(footer).getByLabelText(ACK_AGENT)
    expect(ack).toBe(screen.getByTestId('agent-ack'))
    expect(screen.getByTestId('launch-col-run')).not.toContainElement(ack)
    const launch = screen.getByText(/Launch/).closest('button')!
    expect(footer).toContainElement(launch)
    expect(ack.compareDocumentPosition(launch) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy()
    fireEvent.click(screen.getByTestId('runtime-docker'))
    expect(within(footer).queryByTestId('agent-ack')).not.toBeInTheDocument()
  })

  // The repo list's height comes from LaunchSheet.css (it fills the modal's row on
  // desktop instead of a fixed 200px). jsdom applies no stylesheet, so this pins the
  // structure the CSS depends on: the list sits inside the flexible wrapper inside the
  // stretching section, and carries no inline height cap that would defeat it.
  it('renders the repository list inside the fill-the-row wrapper with no inline height cap', async () => {
    await renderSheet()
    const list = screen.getByTestId('repo-list')
    expect(list).toHaveClass('launch-repo-list')
    expect(list.parentElement).toHaveClass('launch-repo-list-wrap')
    expect(list.parentElement?.parentElement).toHaveClass('launch-repo-section')
    expect(list.style.maxHeight).toBe('')
    expect(list.style.height).toBe('')
  })

  it('still tells the user sessions run as cluster pods when no daemon is connected', async () => {
    await renderSheet({ daemons: [], clusterStatus: CLUSTER_ON })
    expect(
      screen.getByText('No workstation daemon connected — workspaces will run as cluster pods.'),
    ).toBeInTheDocument()
  })

  it('keeps the daemon install hint when no daemon is connected and cluster is not configured', async () => {
    await renderSheet({ daemons: [] })
    expect(screen.getByText(/No daemon connected\. Start it:/)).toBeInTheDocument()
  })
})

// ─── the Run column: what reaches the wire ───────────────────────────────────

describe('LaunchSheet — runtime and kind on the wire', () => {
  let captureBody: { value?: Record<string, unknown> }

  beforeEach(() => {
    captureBody = {}
    useSessionStore.setState({ pendingSessionIds: {}, failedSessions: {} })
    vi.stubGlobal('localStorage', makeMemoryStorage())
  })

  afterEach(() => {
    vi.unstubAllGlobals()
  })

  async function renderSheet(opts?: Parameters<typeof buildFetchMock>[1]) {
    vi.stubGlobal('fetch', buildFetchMock(captureBody, opts))
    render(
      <MemoryRouter>
        <LaunchSheet open={true} onClose={vi.fn()} />
      </MemoryRouter>,
    )
    await screen.findByText('Repository')
    await waitFor(() => expect(screen.queryByText('Checking available engines…')).not.toBeInTheDocument())
  }

  it('sends cluster + agent', async () => {
    await renderSheet({ clusterStatus: CLUSTER_ON, myCreds: { engines: ['claude'], git: true } })
    fireEvent.click(screen.getByText('myrepo'))
    await waitFor(() => expect(screen.getByText(/Launch/)).not.toBeDisabled())
    fireEvent.click(screen.getByText(/Launch/))
    await waitFor(() => expect(captureBody.value).toBeDefined())
    expect(captureBody.value!.runtime).toBe('cluster')
    expect(captureBody.value!.kind).toBe('agent')
  })

  it('sends docker + agent', async () => {
    await renderSheet()
    fireEvent.click(screen.getByText('myrepo'))
    await waitFor(() => expect(screen.getByText(/Launch/)).not.toBeDisabled())
    fireEvent.click(screen.getByText(/Launch/))
    await waitFor(() => expect(captureBody.value).toBeDefined())
    expect(captureBody.value!.runtime).toBe('docker')
    expect(captureBody.value!.kind).toBe('agent')
  })

  it('pre-authorizes the permissions chosen in the Permissions modal, and only those that still apply', async () => {
    await renderSheet({ sessionBoards: { configured: true, boards: [{ id: 'b1', name: 'Product' }] } })
    fireEvent.click(screen.getByText('myrepo'))
    fireEvent.click(screen.getByRole('button', { name: 'Permissions…' }))
    const dialog = screen.getByRole('dialog', { name: 'Permissions' })
    // The local sandbox can only pre-approve sandboxed children: the other row says why it is off.
    const unsandboxed = within(dialog).getByRole('checkbox', { name: 'Start unsandboxed workers without asking' })
    expect(unsandboxed).toBeDisabled()
    expect(within(dialog).getByTestId('pm-children-daemon')).toHaveTextContent("A sandboxed workspace can't pre-approve unsandboxed workers.")
    fireEvent.click(within(dialog).getByRole('checkbox', { name: 'Start sandboxed workers without asking' }))
    fireEvent.change(await within(dialog).findByRole('combobox', { name: 'Access to Product' }), { target: { value: 'read' } })
    expect(within(dialog).getByTestId('pm-summary')).toHaveTextContent('Grant 2')
    fireEvent.click(within(dialog).getByRole('button', { name: 'Save' }))
    await waitFor(() => expect(screen.queryByRole('dialog', { name: 'Permissions' })).toBeNull())
    expect(screen.getByRole('button', { name: 'Permissions… (2)' })).toBeInTheDocument()
    // Held until launch: reopening shows them selected, and Cancel keeps them.
    fireEvent.click(screen.getByRole('button', { name: 'Permissions… (2)' }))
    const again = screen.getByRole('dialog', { name: 'Permissions' })
    expect(within(again).getByRole('combobox', { name: 'Access to Product' })).toHaveValue('read')
    expect(within(again).getAllByTestId('pm-active-row')[1]).toHaveTextContent('Product · Read')
    expect(within(again).getAllByTestId('pm-active-row')).toHaveLength(2)
    fireEvent.click(within(again).getByRole('button', { name: 'Cancel' }))
    await waitFor(() => expect(screen.getByText(/Launch/)).not.toBeDisabled())
    fireEvent.click(screen.getByText(/Launch/))
    await waitFor(() => expect(captureBody.value).toBeDefined())
    expect(captureBody.value!.permissions).toEqual({ children: ['docker'], board_levels: [{ board_id: 'b1', level: 'read' }], mcp_tools: [] })
  })

  it('sends no permissions when none are ticked', async () => {
    await renderSheet()
    fireEvent.click(screen.getByText('myrepo'))
    await waitFor(() => expect(screen.getByText(/Launch/)).not.toBeDisabled())
    fireEvent.click(screen.getByText(/Launch/))
    await waitFor(() => expect(captureBody.value).toBeDefined())
    expect(captureBody.value!.permissions).toBeUndefined()
  })



  it('refuses This machine + Agent + Claude when the daemon has neither the claude CLI nor an API key', async () => {
    await renderSheet({ daemon: { claude_cli_available: false, anthropic_key_set: false } })
    fireEvent.click(screen.getByTestId('runtime-daemon'))
    fireEvent.click(screen.getByText('myrepo'))
    fireEvent.click(screen.getByTestId('agent-ack'))
    expect(screen.getByText(/Launch/)).toBeDisabled()
    expect(screen.getByTestId('launch-blocked-reason')).toHaveTextContent('ANTHROPIC_API_KEY')
    // Another engine on the same machine is fine.
    fireEvent.click(await screen.findByTestId('engine-codex'))
    expect(screen.queryByTestId('launch-blocked-reason')).not.toBeInTheDocument()
  })

  it('does not offer an unavailable engine or allow an empty-target launch', async () => {
    await renderSheet({ daemon: { available_engines: [], sandbox_claude_credential: false } })
    expect(screen.getByText(/No engines available/)).toBeInTheDocument()
    expect(screen.queryByTestId('engine-claude')).not.toBeInTheDocument()
    fireEvent.click(screen.getByText('myrepo'))
    expect(screen.getByText(/Launch/)).toBeDisabled()
  })

  it('uses known empty discovery when no sandbox credential is available', async () => {
    await renderSheet({ daemon: { available_engines: [], sandbox_claude_credential: false } })
    expect(screen.getByText(/No engines available/)).toBeInTheDocument()
  })

  it('does not turn a missing engine list into a Claude warning on This machine', async () => {
    // A keychain login or a CLAUDE_CODE_OAUTH_TOKEN in the service environment
    // runs Claude on the host without the credentials file available_engines
    // looks for, so a null list there still means "unknown".
    await renderSheet({ daemon: { available_engines: null, sandbox_claude_credential: false } })
    fireEvent.click(screen.getByTestId('runtime-daemon'))
    expect(screen.getByTestId('runtime-daemon')).toHaveAttribute('aria-checked', 'true')
    expect(screen.queryByTestId('sandbox-claude-missing')).not.toBeInTheDocument()
    expect(screen.queryByTestId('engine-missing-warning')).not.toBeInTheDocument()
  })

  it('does not warn about the sandbox when the daemon has a token or key but no credentials file', async () => {
    // available_engines lacks claude (no ~/.claude credentials file), but the
    // daemon passes CLAUDE_CODE_OAUTH_TOKEN / ANTHROPIC_API_KEY in.
    await renderSheet({ daemon: { available_engines: [], sandbox_claude_credential: true } })
    expect(screen.getByTestId('runtime-docker')).toHaveAttribute('aria-checked', 'true')
    expect(screen.queryByTestId('sandbox-claude-missing')).not.toBeInTheDocument()
    expect(screen.queryByTestId('engine-missing-warning')).not.toBeInTheDocument()
  })

  it('says nothing about the sandbox credential for an older daemon that does not report it', async () => {
    await renderSheet({ daemon: { available_engines: null } })
    expect(screen.queryByTestId('sandbox-claude-missing')).not.toBeInTheDocument()
    expect(screen.queryByTestId('engine-missing-warning')).not.toBeInTheDocument()
  })

  it('shows a dismissible note when the repository list failed to refresh', async () => {
    await renderSheet({ reposStaleAt: '2026-09-27T10:00:00Z' })
    expect(screen.getByTestId('repos-stale-note')).toHaveTextContent(/check your token/i)
    fireEvent.click(screen.getByTestId('repos-stale-dismiss'))
    expect(screen.queryByTestId('repos-stale-note')).not.toBeInTheDocument()
  })

  it('explains how to add a repository when the list is empty', async () => {
    await renderSheet({ noRepos: true })
    const hint = screen.getByTestId('repos-empty-hint')
    expect(hint).toHaveTextContent(
      'Type owner/name or paste a Git URL to clone a repository, or connect GitHub/GitLab in Settings to list yours.',
    )
    expect(within(hint).getByRole('link', { name: 'Settings' })).toHaveAttribute('href', expect.stringMatching(/\/settings$/))
    // The picker still offers its two fixed entries.
    expect(screen.getByTestId('no-repo-option')).toBeInTheDocument()
  })

  it('hides the empty-list hint when repositories are listed', async () => {
    await renderSheet()
    expect(screen.queryByTestId('repos-empty-hint')).not.toBeInTheDocument()
  })

  it('shows no repository note when the list is fresh', async () => {
    await renderSheet()
    expect(screen.queryByTestId('repos-stale-note')).not.toBeInTheDocument()
  })

  it('allows This machine + Agent + Claude with the claude CLI and no key', async () => {
    await renderSheet({ daemon: { claude_cli_available: true, anthropic_key_set: false } })
    fireEvent.click(screen.getByTestId('runtime-daemon'))
    fireEvent.click(screen.getByText('myrepo'))
    fireEvent.click(screen.getByTestId('agent-ack'))
    expect(screen.queryByTestId('launch-blocked-reason')).not.toBeInTheDocument()
    await waitFor(() => expect(screen.getByText(/Launch/)).not.toBeDisabled())
  })

  it('sends daemon + agent once acknowledged', async () => {
    await renderSheet()
    fireEvent.click(screen.getByTestId('runtime-daemon'))
    fireEvent.click(screen.getByText('myrepo'))
    fireEvent.click(screen.getByTestId('agent-ack'))
    await waitFor(() => expect(screen.getByText(/Launch/)).not.toBeDisabled())
    fireEvent.click(screen.getByText(/Launch/))
    await waitFor(() => expect(captureBody.value).toBeDefined())
    expect(captureBody.value!.runtime).toBe('daemon')
    expect(captureBody.value!.kind).toBe('agent')
  })


})

// ─── the Run column: rules between the options ───────────────────────────────

describe('LaunchSheet — Run column rules', () => {
  let captureBody: { value?: Record<string, unknown> }

  beforeEach(() => {
    captureBody = {}
    useSessionStore.setState({ pendingSessionIds: {}, failedSessions: {} })
    vi.stubGlobal('localStorage', makeMemoryStorage())
  })

  afterEach(() => {
    vi.unstubAllGlobals()
  })

  async function renderSheet(opts?: Parameters<typeof buildFetchMock>[1]) {
    vi.stubGlobal('fetch', buildFetchMock(captureBody, opts))
    render(
      <MemoryRouter>
        <LaunchSheet open={true} onClose={vi.fn()} />
      </MemoryRouter>,
    )
    await screen.findByText('Repository')
    await waitFor(() => expect(screen.queryByText('Checking available engines…')).not.toBeInTheDocument())
  }

  it('hides Terminal on every runtime', async () => {
    await renderSheet({ clusterStatus: CLUSTER_ON })
    expect(screen.queryByTestId('kind-tmux')).not.toBeInTheDocument()
    fireEvent.click(screen.getByTestId('runtime-docker'))
    expect(screen.queryByTestId('kind-tmux')).not.toBeInTheDocument()
    fireEvent.click(screen.getByTestId('runtime-daemon'))
    expect(screen.queryByTestId('kind-tmux')).not.toBeInTheDocument()
  })

  it('disables the cluster card with a reason when no cluster is configured', async () => {
    await renderSheet()
    expect(screen.getByTestId('runtime-cluster')).toBeDisabled()
    expect(screen.getByTestId('runtime-cluster-reason')).toHaveTextContent(
      'No cluster runtime is configured on this server.',
    )
  })

  it('disables both daemon-backed cards when no daemon is connected', async () => {
    await renderSheet({ daemons: [], clusterStatus: CLUSTER_ON })
    expect(screen.getByTestId('runtime-docker')).toBeDisabled()
    expect(screen.getByTestId('runtime-daemon')).toBeDisabled()
    expect(screen.getByTestId('runtime-cluster')).not.toBeDisabled()
  })

  it('warns, without blocking, when the daemon has no sandbox image built', async () => {
    await renderSheet({ daemon: { sandbox_available: false } })
    // Default landed on this machine; choosing the sandbox anyway is allowed.
    fireEvent.click(screen.getByTestId('runtime-docker'))
    expect(screen.getByTestId('sandbox-image-warning')).toHaveTextContent(
      "workstation hasn't built the sandbox image yet",
    )
    expect(screen.getByTestId('runtime-docker')).not.toBeDisabled()
  })

  // Unattended: one box, off by default, and the launch always says which.
  it('launches interactive unless Unattended is ticked', async () => {
    await renderSheet()
    const box = screen.getByTestId('unattended-toggle')
    expect(box).not.toBeChecked()
    expect(screen.getByLabelText('Verbosity')).toHaveValue('')
    expect(screen.getByLabelText(/Unattended/)).toBe(box)
    expect(screen.getByTestId('launch-unattended')).toHaveTextContent(
      'Decide and finish without waiting for you.',
    )
    await waitFor(() => expect(screen.getByText(/Launch/)).not.toBeDisabled())
    fireEvent.click(screen.getByText(/Launch/))
    await waitFor(() => expect(captureBody.value).toBeDefined())
    expect(captureBody.value!.interaction).toBe('interactive')
    expect(captureBody.value!.verbosity).toBeUndefined()
  })

  it('launches unattended when the box is ticked', async () => {
    await renderSheet()
    fireEvent.click(screen.getByTestId('unattended-toggle'))
    expect(screen.getByTestId('unattended-toggle')).toBeChecked()
    await waitFor(() => expect(screen.getByText(/Launch/)).not.toBeDisabled())
    fireEvent.click(screen.getByText(/Launch/))
    await waitFor(() => expect(captureBody.value).toBeDefined())
    expect(captureBody.value!.interaction).toBe('unattended')
  })

  it('launches with verbosity independently of unattended mode', async () => {
    await renderSheet()
    fireEvent.change(screen.getByLabelText('Verbosity'), {target:{value:'terse'}})
    fireEvent.click(screen.getByTestId('unattended-toggle'))
    await waitFor(() => expect(screen.getByText(/Launch/)).not.toBeDisabled())
    fireEvent.click(screen.getByText(/Launch/))
    await waitFor(() => expect(captureBody.value).toBeDefined())
    expect(captureBody.value!.verbosity).toBe('terse')
    expect(captureBody.value!.interaction).toBe('unattended')
  })

  it('launches an agent with the selected interaction mode', async () => {
    await renderSheet()
    fireEvent.click(screen.getByTestId('unattended-toggle'))
    expect(screen.queryByTestId('kind-tmux')).not.toBeInTheDocument()
    await waitFor(() => expect(screen.getByText(/Launch/)).not.toBeDisabled())
    fireEvent.click(screen.getByText(/Launch/))
    await waitFor(() => expect(captureBody.value).toBeDefined())
    expect(captureBody.value!.kind).toBe('agent')
    expect(captureBody.value!.interaction).toBe('unattended')
  })

  it('keeps the agent permissions note on both desktop runtimes', async () => {
    await renderSheet()
    expect(screen.getByTestId('agent-permissions-note')).toHaveTextContent(AGENT_NO_PROMPTS)
    expect(screen.queryByTestId('skip-permissions-toggle')).not.toBeInTheDocument()
    fireEvent.click(screen.getByTestId('runtime-daemon'))
    expect(screen.getByTestId('agent-permissions-note')).toHaveTextContent(AGENT_NO_PROMPTS)
    expect(screen.queryByTestId('skip-permissions-toggle')).not.toBeInTheDocument()
  })

  // A remembered OpenClaw is picked before any daemon or cluster data has
  // arrived, so the runtime default must account for it — otherwise the sheet
  // opens on Cluster pod with OpenClaw selected: a disabled card that is also
  // the current choice, and a Launch that would post a request the server
  // refuses.
  it('a remembered OpenClaw opens on this machine, never on a disabled card', async () => {
    localStorage.setItem('blerg.launch.engine', 'openclaw')
    await renderSheet({ clusterStatus: CLUSTER_ON })
    expect(screen.getByTestId('engine-openclaw')).toHaveAttribute('aria-pressed', 'true')
    expect(screen.getByTestId('runtime-daemon')).toHaveAttribute('aria-checked', 'true')
    expect(screen.getByTestId('runtime-cluster')).toHaveAttribute('aria-checked', 'false')
  })

  // The belt to that braces: whatever left a disabled runtime selected, Launch
  // refuses and says why, next to the button rather than three columns away.
  it('Launch is disabled, with the reason, while the selected runtime is disabled', async () => {
    await renderSheet({ daemons: [] })
    expect(screen.getByTestId('runtime-daemon')).toHaveAttribute('aria-checked', 'true')
    expect(screen.getByTestId('runtime-daemon')).toBeDisabled()
    fireEvent.click(screen.getByText('myrepo'))
    const launch = screen.getByText(/Launch/)
    expect(launch).toBeDisabled()
    expect(screen.getByTestId('launch-blocked-reason')).toHaveTextContent(NO_DAEMON_REASON)
    fireEvent.click(launch)
    expect(captureBody.value).toBeUndefined()
  })

  it('offers OpenClaw on its host target and closes off sandboxed runtimes', async () => {
    await renderSheet({ clusterStatus: CLUSTER_ON })
    expect(screen.queryByTestId('engine-openclaw')).not.toBeInTheDocument()
    fireEvent.click(screen.getByTestId('runtime-daemon'))
    fireEvent.click(await screen.findByTestId('engine-openclaw'))
    expect(screen.getByTestId('runtime-daemon')).toHaveAttribute('aria-checked', 'true')
    expect(screen.getByTestId('runtime-docker')).toBeDisabled()
    expect(screen.getByTestId('runtime-cluster')).toBeDisabled()
    expect(screen.getByTestId('runtime-docker-reason')).toHaveTextContent('OpenClaw runs only on the host')

    fireEvent.click(screen.getByText('myrepo'))
    fireEvent.click(screen.getByTestId('agent-ack'))
    await waitFor(() => expect(screen.getByText(/Launch/)).not.toBeDisabled())
    fireEvent.click(screen.getByText(/Launch/))
    await waitFor(() => expect(captureBody.value).toBeDefined())
    expect(captureBody.value!.engine).toBe('openclaw')
    expect(captureBody.value!.runtime).toBe('daemon')
  })

  it('re-asks for the acknowledgement when the runtime changes', async () => {
    await renderSheet()
    fireEvent.click(screen.getByTestId('runtime-daemon'))
    fireEvent.click(screen.getByTestId('agent-ack'))
    expect(screen.getByTestId('agent-ack')).toBeChecked()
    fireEvent.click(screen.getByTestId('runtime-docker'))
    fireEvent.click(screen.getByTestId('runtime-daemon'))
    expect(screen.getByTestId('agent-ack')).not.toBeChecked()
    expect(screen.getByLabelText(ACK_AGENT)).toBeInTheDocument()
  })

  it('hides engines unavailable on the cluster', async () => {
    await renderSheet({ clusterStatus: { configured: true, available_engines: ['claude'] } })
    expect(screen.queryByTestId('engine-codex')).not.toBeInTheDocument()
    expect(screen.queryByText('Engine', { exact: true })).not.toBeInTheDocument()
  })

  it('shows no warning when the picked engine is available on cluster runtime', async () => {
    await renderSheet({ clusterStatus: { configured: true, available_engines: ['claude', 'codex'] } })
    fireEvent.click(await screen.findByTestId('engine-codex'))
    expect(screen.queryByText(/has no credentials configured/)).not.toBeInTheDocument()
  })
})

// ─── cluster credential preflight (now inline in the Run column) ─────────────

describe('LaunchSheet — cluster credential preflight', () => {
  let captureBody: { value?: Record<string, unknown> }

  beforeEach(() => {
    captureBody = {}
    useSessionStore.setState({ pendingSessionIds: {}, failedSessions: {} })
    vi.stubGlobal('localStorage', makeMemoryStorage())
  })

  afterEach(() => {
    vi.unstubAllGlobals()
  })

  async function renderClusterAgent(opts: Parameters<typeof buildFetchMock>[1]) {
    vi.stubGlobal('fetch', buildFetchMock(captureBody, opts))
    render(
      <MemoryRouter>
        <LaunchSheet open={true} onClose={vi.fn()} />
      </MemoryRouter>,
    )
    await screen.findByText('Repository')
    await waitFor(() => expect(screen.queryByText('Checking available engines…')).not.toBeInTheDocument())
    // Cluster is the default wherever it is configured — assert that rather
    // than clicking, so the preflight cases also cover the default path.
    expect(screen.getByTestId('runtime-cluster')).toHaveAttribute('aria-checked', 'true')
  }

  it('does not offer an engine absent from caller-scoped cluster discovery', async () => {
    await renderClusterAgent({ daemons: [], clusterStatus: CLUSTER_ON, myCreds: { engines: ['claude'], git: true } })
    expect(screen.queryByTestId('engine-codex')).not.toBeInTheDocument()
    expect(screen.queryByText('Engine', { exact: true })).not.toBeInTheDocument()
  })

  it('does not block when the engine comes from the user\'s own credentials', async () => {
    await renderClusterAgent({
      daemons: [],
      clusterStatus: CLUSTER_ON,
      myCreds: { engines: ['claude', 'codex'], git: true },
    })
    fireEvent.click(await screen.findByTestId('engine-codex'))
    fireEvent.click(screen.getByText('myrepo'))

    expect(screen.queryByTestId('cluster-engine-block')).not.toBeInTheDocument()
    expect(screen.queryByText(/has no credentials configured/)).not.toBeInTheDocument()
    await waitFor(() => expect(screen.getByText(/Launch/).closest('button')).not.toBeDisabled())
  })

  it('uses scoped discovery rather than unknown legacy credential metadata', async () => {
    await renderClusterAgent({ daemons: [], clusterStatus: CLUSTER_ON, myCreds: 'fail' })
    expect(screen.queryByTestId('engine-codex')).not.toBeInTheDocument()
    fireEvent.click(screen.getByText('myrepo'))
    await waitFor(() => expect(screen.getByText(/Launch/).closest('button')).not.toBeDisabled())
  })

  it('warns (without blocking) when neither the user nor the operator has a GitHub credential', async () => {
    await renderClusterAgent({
      daemons: [],
      clusterStatus: CLUSTER_ON,
      myCreds: { engines: ['claude'], git: false },
    })
    fireEvent.click(screen.getByText('myrepo'))

    const warning = screen.getByTestId('cluster-git-warning')
    expect(warning).toHaveTextContent(
      'No GitHub credential — this workspace can only clone public repositories and cannot push. Add one in Settings.',
    )
    expect(within(warning).getByRole('link', { name: 'Settings' })).toHaveAttribute('href', `${coreOrigin()}/settings`)
    await waitFor(() => expect(screen.getByText(/Launch/).closest('button')).not.toBeDisabled())
  })

  it('shows no git warning when the user has their own GitHub credential', async () => {
    await renderClusterAgent({
      daemons: [],
      clusterStatus: CLUSTER_ON,
      myCreds: { engines: ['claude'], git: true },
    })
    expect(screen.queryByTestId('cluster-git-warning')).not.toBeInTheDocument()
  })

  it('shows no git warning when the operator has a shared git token', async () => {
    await renderClusterAgent({
      daemons: [],
      clusterStatus: { ...CLUSTER_ON, git_configured: true },
      myCreds: { engines: ['claude'], git: false },
    })
    expect(screen.queryByTestId('cluster-git-warning')).not.toBeInTheDocument()
  })

  it('shows no git warning while personal credentials are unknown', async () => {
    await renderClusterAgent({ daemons: [], clusterStatus: CLUSTER_ON, myCreds: 'fail' })
    expect(screen.queryByTestId('cluster-git-warning')).not.toBeInTheDocument()
  })

  it('accepts a typed org/name repository and sends it as typed', async () => {
    await renderClusterAgent({
      daemons: [],
      clusterStatus: CLUSTER_ON,
      myCreds: { engines: ['claude'], git: true },
    })
    const repoInput = screen.getByPlaceholderText('org/name')
    fireEvent.change(repoInput, { target: { value: 'acme/widget' } })
    fireEvent.click(screen.getByText('Use acme/widget'))
    await waitFor(() => expect(screen.getByText(/Launch/)).not.toBeDisabled())
    fireEvent.click(screen.getByText(/Launch/))

    await waitFor(() => expect(captureBody.value).toBeDefined())
    expect(captureBody.value!.repo).toBe('acme/widget')
    expect(captureBody.value!.runtime).toBe('cluster')
    expect(captureBody.value!.new_repo).toBeUndefined()
  })

  // M2: a cluster pod resolves the repo into a clone URL, and a bare name is
  // only resolvable when the server has an org configured. Picking a repo out
  // of the list must send the same org/name a typed entry does.
  it('sends the full org/name when a listed repo is picked on cluster runtime', async () => {
    await renderClusterAgent({
      daemons: [],
      clusterStatus: CLUSTER_ON,
      myCreds: { engines: ['claude'], git: true },
    })
    fireEvent.click(screen.getByText('myrepo'))
    await waitFor(() => expect(screen.getByText(/Launch/)).not.toBeDisabled())
    fireEvent.click(screen.getByText(/Launch/))

    await waitFor(() => expect(captureBody.value).toBeDefined())
    expect(captureBody.value!.selection).toEqual({ members: [], hosted: [{ provider: 'github', full_name: 'org/myrepo' }] })
    expect(captureBody.value!.runtime).toBe('cluster')
  })

  // A local-only folder whose origin is a known GitHub remote: its folder
  // name ("entertainment") differs from the repository's, and the cluster
  // must be sent the remote's org/name — never the bare folder name.
  const LOCAL_KNOWN = {
    name: 'entertainment', full_name: 'example-org/example-repo', remote: 'example-org/example-repo',
    checked_out: ['workstation'], is_local: true, cloneable: true,
  }
  const LOCAL_UNKNOWN = {
    name: 'scratchpad', full_name: 'scratchpad', checked_out: ['workstation'], is_local: true, cloneable: false,
  }

  it('keeps cluster workspace OFF while retaining a scalar hosted launch', async () => {
    await renderClusterAgent({ clusterStatus: { ...CLUSTER_ON, workspace_capabilities: {} }, myCreds: { engines: ['claude'], git: true }, extraRepos: [LOCAL_KNOWN] })
    expect(screen.queryByRole('group', { name: 'Hosted repositories' })).toBeNull()
    expect(screen.queryByText('entertainment')).toBeNull()
    expect(screen.getByText('Workspaces and owner shells are not enabled for this runtime.')).toBeInTheDocument()
    fireEvent.click(screen.getByText('myrepo'))
    fireEvent.click(screen.getByText(/Launch/))
    await waitFor(() => expect(captureBody.value).toBeDefined())
    expect(captureBody.value!.selection).toBeUndefined()
    expect(captureBody.value!.repo).toBe('org/myrepo')
  })

  it('keeps local origins separate from the authorized hosted cluster list', async () => {
    await renderClusterAgent({ clusterStatus: CLUSTER_ON, myCreds: { engines: ['claude'], git: true }, extraRepos: [LOCAL_KNOWN] })
    expect(screen.queryByText('entertainment')).toBeNull()
    expect(screen.queryByText('example-org/example-repo')).toBeNull()
    expect(screen.getByRole('group', { name: 'Hosted repositories' })).toBeTruthy()
  })

  it('labels a GitLab repository and sends its provider with a cluster launch', async () => {
    await renderClusterAgent({
      clusterStatus: CLUSTER_ON,
      myCreds: { engines: ['claude'], git: true, git_providers: ['gitlab'] },
      extraRepos: [
        { name: 'lab-tool', full_name: 'example-group/lab-tool', provider: 'gitlab', checked_out: [] },
      ],
    })
    expect(screen.getByTestId('repo-provider')).toHaveTextContent('GitLab')
    fireEvent.click(screen.getByText('lab-tool'))
    await waitFor(() => expect(screen.getByText(/Launch/)).not.toBeDisabled())
    fireEvent.click(screen.getByText(/Launch/))
    await waitFor(() => expect(captureBody.value).toBeDefined())
    expect(captureBody.value!.selection).toEqual({ members: [], hosted: [{ provider: 'gitlab', full_name: 'example-group/lab-tool' }] })
  })

  it('blocks a local-only folder with no GitHub remote on cluster runtime and asks for org/name', async () => {
    await renderClusterAgent({
      clusterStatus: CLUSTER_ON,
      myCreds: { engines: ['claude'], git: true },
      extraRepos: [LOCAL_UNKNOWN],
    })
    expect(screen.queryByText('scratchpad')).toBeNull()
    expect(captureBody.value).toBeUndefined()

    // Resolving it through the existing free-text org/name entry unblocks.
    fireEvent.change(screen.getByPlaceholderText('org/name'), { target: { value: 'example-org/scratchpad' } })
    fireEvent.click(screen.getByText('Use example-org/scratchpad'))
    expect(screen.queryByTestId('cluster-repo-unresolved')).not.toBeInTheDocument()
    await waitFor(() => expect(screen.getByText(/Launch/)).not.toBeDisabled())
    fireEvent.click(screen.getByText(/Launch/))
    await waitFor(() => expect(captureBody.value).toBeDefined())
    expect(captureBody.value!.repo).toBe('example-org/scratchpad')
  })

  it('does not block a remote-less local folder on a daemon runtime, which uses the folder name', async () => {
    await renderClusterAgent({
      clusterStatus: CLUSTER_ON,
      myCreds: { engines: ['claude'], git: true },
      extraRepos: [LOCAL_UNKNOWN],
    })
    fireEvent.click(screen.getByTestId('runtime-docker'))
    fireEvent.click(screen.getByText('scratchpad'))
    expect(screen.queryByTestId('cluster-repo-unresolved')).not.toBeInTheDocument()
    await waitFor(() => expect(screen.getByText(/Launch/)).not.toBeDisabled())
    fireEvent.click(screen.getByText(/Launch/))
    await waitFor(() => expect(captureBody.value).toBeDefined())
    expect(captureBody.value!.repo).toBe('scratchpad')
    expect(captureBody.value!.runtime).toBe('docker')
  })

  // A daemon clone of a GitLab repository must name GitLab: a bare name
  // would be qualified with the daemon's GitHub org — a different repo.
  it('sends owner/name and provider when a daemon must clone a GitLab repository', async () => {
    await renderClusterAgent({
      clusterStatus: CLUSTER_ON,
      myCreds: { engines: ['claude'], git: true, git_providers: ['gitlab'] },
      extraRepos: [
        { name: 'lab-tool', full_name: 'example-group/lab-tool', provider: 'gitlab', checked_out: [] },
      ],
    })
    fireEvent.click(screen.getByTestId('runtime-docker'))
    fireEvent.click(screen.getByText('lab-tool'))
    await waitFor(() => expect(screen.getByText(/Clone & Launch|Launch/)).not.toBeDisabled())
    fireEvent.click(screen.getByText(/Clone & Launch|Launch/))
    await waitFor(() => expect(captureBody.value).toBeDefined())
    expect(captureBody.value!.repo).toBe('example-group/lab-tool')
    expect(captureBody.value!.provider).toBe('gitlab')
  })

  it('keeps the bare folder name and sends no provider for a checked-out repo on a daemon', async () => {
    await renderClusterAgent({ clusterStatus: CLUSTER_ON, myCreds: { engines: ['claude'], git: true } })
    fireEvent.click(screen.getByTestId('runtime-docker'))
    fireEvent.click(screen.getByText('myrepo'))
    await waitFor(() => expect(screen.getByText(/Launch/)).not.toBeDisabled())
    fireEvent.click(screen.getByText(/Launch/))
    await waitFor(() => expect(captureBody.value).toBeDefined())
    expect(captureBody.value!.repo).toBe('myrepo')
    expect(captureBody.value!.provider).toBeUndefined()
  })

  // A cluster pod is built from a clone and discarded at the end of the
  // session, so "New folder" becomes "New repository": the server creates
  // owner/name on the person's git host and the pod clones it.
  it('offers "New repository" on cluster runtime and sends new_repo with provider and visibility', async () => {
    await renderClusterAgent({
      daemons: [],
      clusterStatus: CLUSTER_ON,
      myCreds: { engines: ['claude'], git: true, git_providers: ['github'] },
    })
    expect(screen.queryByText('New folder')).not.toBeInTheDocument()
    fireEvent.click(screen.getByTestId('new-folder-option'))
    expect(screen.getByText('type owner/name above ↑')).toBeInTheDocument()
    expect(screen.getByText(/Launch/).closest('button')).toBeDisabled()

    fireEvent.change(screen.getByPlaceholderText('you/new-project'), { target: { value: 'me/new-proj' } })
    expect(screen.getByText('Create "me/new-proj" on GitHub')).toBeInTheDocument()
    expect(screen.queryByTestId('new-repo-token-note')).not.toBeInTheDocument()
    fireEvent.click(screen.getByTestId('new-repo-visibility-public'))
    expect(screen.getByText('Create & Launch →')).toBeInTheDocument()
    fireEvent.click(screen.getByText('Create & Launch →'))
    await waitFor(() => expect(captureBody.value).toBeDefined())
    expect(captureBody.value).toMatchObject({ repo: 'me/new-proj', provider: 'github', new_repo: true, visibility: 'public', runtime: 'cluster' })
    expect(captureBody.value!.clone).toBeUndefined()
    expect(captureBody.value!.no_repo).toBeUndefined()
  })

  it('warns, without blocking, when the person has no token for the new repository\'s provider', async () => {
    await renderClusterAgent({
      daemons: [],
      clusterStatus: CLUSTER_ON,
      myCreds: { engines: ['claude'], git: true, git_providers: ['github'] },
    })
    fireEvent.click(screen.getByTestId('new-folder-option'))
    fireEvent.change(screen.getByPlaceholderText('you/new-project'), { target: { value: 'grp/tool' } })
    fireEvent.click(screen.getByTestId('new-repo-provider-gitlab'))
    expect(screen.getByText('Create "grp/tool" on GitLab')).toBeInTheDocument()
    expect(screen.getByTestId('new-repo-token-note')).toHaveTextContent('No GitLab token in Settings')
    await waitFor(() => expect(screen.getByText(/Launch/).closest('button')).not.toBeDisabled())
    fireEvent.click(screen.getByText('Create & Launch →'))
    await waitFor(() => expect(captureBody.value).toBeDefined())
    expect(captureBody.value).toMatchObject({ repo: 'grp/tool', provider: 'gitlab', new_repo: true, visibility: 'private' })
  })

  it('does not accept a URL as a new repository name', async () => {
    await renderClusterAgent({
      daemons: [],
      clusterStatus: CLUSTER_ON,
      myCreds: { engines: ['claude'], git: true, git_providers: ['github'] },
    })
    fireEvent.click(screen.getByTestId('new-folder-option'))
    fireEvent.change(screen.getByPlaceholderText('you/new-project'), { target: { value: 'https://github.com/me/x' } })
    expect(screen.getByText(/Launch/).closest('button')).toBeDisabled()
  })
})

describe('LaunchSheet — Claude model and effort', () => {
  let captureBody: { value?: Record<string, unknown> }
  let storage: Storage

  const LIVE = {
    source: 'live',
    fetched_at: '2026-09-26T00:00:00Z',
    models: [
      { id: 'claude-opus-9', name: 'Opus 9', description: 'Biggest', section: 'main', efforts: ['low', 'medium', 'high', 'xhigh', 'max'], default_effort: 'medium' },
      { id: 'claude-sonnet-9', name: 'Sonnet 9', description: 'Everyday', section: 'main', efforts: ['low', 'high', 'max'], default_effort: 'high' },
      { id: 'claude-haiku-9', name: 'Haiku 9', description: 'Fast', section: 'main', efforts: [] },
      { id: 'claude-opus-8', name: 'Opus 8', description: '', section: 'overflow', efforts: ['low', 'high'], default_effort: 'low' },
      // A hostile entry the client drops on its own.
      { id: 'rm -rf /', name: 'Bad', section: 'main', efforts: [] },
    ],
  }

  beforeEach(() => {
    captureBody = {}
    useSessionStore.setState({ pendingSessionIds: {}, failedSessions: {} })
    storage = makeMemoryStorage()
    vi.stubGlobal('localStorage', storage)
  })

  afterEach(() => {
    vi.unstubAllGlobals()
  })

  async function renderSheet(opts?: Parameters<typeof buildFetchMock>[1]) {
    vi.stubGlobal('fetch', buildFetchMock(captureBody, opts))
    render(
      <MemoryRouter>
        <LaunchSheet open={true} onClose={vi.fn()} />
      </MemoryRouter>,
    )
    await screen.findByText('Repository')
    await waitFor(() => expect(screen.queryByText('Checking available engines…')).not.toBeInTheDocument())
  }

  async function launch() {
    fireEvent.click(screen.getByText('myrepo'))
    await waitFor(() => expect(screen.getByText(/Launch/)).not.toBeDisabled())
    fireEvent.click(screen.getByText(/Launch/))
    await waitFor(() => expect(captureBody.value).toBeDefined())
    return captureBody.value!
  }

  // Card #151: a change of where it runs keeps the person's model and effort.
  const M = (id: string, name: string, efforts = ['low', 'medium', 'high', 'xhigh'], default_effort = 'medium') =>
    ({ id, name, description: '', section: 'main', efforts, default_effort })
  const BOTH = { source: 'live', models: [M('claude-opus-5-5', 'Opus 5.5'), M('claude-sonnet-5-5', 'Sonnet 5.5')] }
  const pressed = () => screen.getAllByRole('button').filter(b => b.dataset.testid?.startsWith('model-claude') && b.getAttribute('aria-pressed') === 'true').map(b => b.dataset.testid)

  it('keeps the model and effort from docker to the cluster to this machine', async () => {
    await renderSheet({ clusterStatus: CLUSTER_ON, modelsByEngine: { 'claude?runtime=cluster': BOTH, 'claude?daemon_id=d1': BOTH } })
    fireEvent.click(screen.getByTestId('runtime-docker'))
    fireEvent.click(await screen.findByTestId('model-claude-opus-5-5'))
    fireEvent.click(screen.getByTestId('effort-xhigh'))
    for (const place of ['runtime-cluster', 'runtime-daemon', 'runtime-docker']) {
      fireEvent.click(screen.getByTestId(place))
      await waitFor(() => expect(pressed()).toEqual(['model-claude-opus-5-5']))
      expect(screen.getByTestId('effort-xhigh')).toHaveAttribute('aria-checked', 'true')
      expect(screen.queryByTestId('model-keep-notice')).not.toBeInTheDocument()
    }
  })

  it('a model the new place does not offer: switched, and said beside the highlighted field', async () => {
    const clusterOnly = { source: 'live', models: [M('claude-sonnet-5-5', 'Sonnet 5.5')] }
    await renderSheet({ clusterStatus: CLUSTER_ON, modelsByEngine: { 'claude?runtime=cluster': clusterOnly, 'claude?daemon_id=d1': BOTH } })
    fireEvent.click(screen.getByTestId('runtime-docker'))
    fireEvent.click(await screen.findByTestId('model-claude-opus-5-5'))
    fireEvent.click(screen.getByTestId('runtime-cluster'))
    const notice = await screen.findByTestId('model-keep-notice')
    expect(notice).toHaveTextContent("Opus 5.5 isn't available in the cluster: switched to Sonnet 5.5")
    expect(screen.getByTestId('model-field')).toHaveAttribute('data-notice', 'true')
    expect(pressed()).toEqual(['model-claude-sonnet-5-5'])
    // Back where it is offered: the person's choice is there again, and nothing is said.
    fireEvent.click(screen.getByTestId('runtime-docker'))
    await waitFor(() => expect(pressed()).toEqual(['model-claude-opus-5-5']))
    expect(screen.queryByTestId('model-keep-notice')).not.toBeInTheDocument()
  })

  it('the same model under another id in the new place is kept, silently', async () => {
    const renamed = { source: 'live', models: [M('claude-opus-5-5-20261001', 'Opus 5.5'), M('claude-sonnet-5-5', 'Sonnet 5.5')] }
    await renderSheet({ clusterStatus: CLUSTER_ON, modelsByEngine: { 'claude?runtime=cluster': renamed, 'claude?daemon_id=d1': BOTH } })
    fireEvent.click(screen.getByTestId('runtime-docker'))
    fireEvent.click(await screen.findByTestId('model-claude-opus-5-5'))
    fireEvent.click(screen.getByTestId('runtime-cluster'))
    await waitFor(() => expect(screen.getByTestId('model-claude-opus-5-5-20261001')).toHaveAttribute('aria-pressed', 'true'))
    expect(screen.queryByTestId('model-keep-notice')).not.toBeInTheDocument()
  })

  it('a model list that arrives late does not reset a choice already made', async () => {
    let release: () => void = () => {}
    const held = new Promise<void>(r => { release = r })
    const inner = buildFetchMock(captureBody, { clusterStatus: CLUSTER_ON, modelsByEngine: { 'claude?runtime=cluster': BOTH, 'claude?daemon_id=d1': BOTH } })
    let holdCluster = false
    vi.stubGlobal('fetch', vi.fn(async (url: string, init?: RequestInit) => {
      if (holdCluster && url.startsWith('/api/models/claude?runtime=cluster')) await held
      return inner(url, init)
    }))
    render(<MemoryRouter><LaunchSheet open={true} onClose={vi.fn()} /></MemoryRouter>)
    await screen.findByText('Repository')
    fireEvent.click(screen.getByTestId('runtime-docker'))
    fireEvent.click(await screen.findByTestId('model-claude-opus-5-5'))
    holdCluster = true
    clearLaunchCache()
    fireEvent.click(screen.getByTestId('runtime-cluster'))
    // While the cluster's list is on its way, nothing is said to have switched.
    expect(screen.queryByTestId('model-keep-notice')).not.toBeInTheDocument()
    release()
    await waitFor(() => expect(pressed()).toEqual(['model-claude-opus-5-5']))
    expect(screen.queryByTestId('model-keep-notice')).not.toBeInTheDocument()
  })

  it('shows the fetched list, preselects Sonnet with its default effort, and sends the full id', async () => {
    await renderSheet({ models: LIVE })
    await screen.findByTestId('model-claude-opus-9')
    expect(screen.queryByTestId('model-claude-opus-5-5')).not.toBeInTheDocument()
    expect(screen.queryByText('Bad')).not.toBeInTheDocument()
    expect(screen.getByTestId('model-claude-opus-8').tagName).toBe('OPTION')
    expect(screen.getByTestId('model-claude-sonnet-9')).toHaveAttribute('aria-pressed', 'true')
    expect(screen.getByTestId('effort-high')).toHaveAttribute('aria-checked', 'true')
    expect(screen.queryByTestId('models-fallback')).not.toBeInTheDocument()
    const body = await launch()
    expect(body.model).toBe('claude-sonnet-9')
    expect(body.effort).toBe('high')
  })

  it('falls back to the built-in list when the fetch fails, and still launches', async () => {
    await renderSheet({ models: 'fail' })
    await screen.findByTestId('models-fallback')
    expect(screen.getByTestId('model-claude-opus-5-5')).toBeInTheDocument()
    expect(screen.getByTestId('model-claude-sonnet-5')).toHaveAttribute('aria-pressed', 'true')
    const body = await launch()
    expect(body.model).toBe('claude-sonnet-5')
    expect(body.effort).toBe('high')
  })

  it("re-preselects the new model's default effort when the model changes", async () => {
    await renderSheet({ models: LIVE })
    fireEvent.click(await screen.findByTestId('model-claude-opus-9'))
    expect(screen.getByTestId('effort-medium')).toHaveAttribute('aria-checked', 'true')
    fireEvent.change(screen.getByTestId('model-more'), { target: { value: 'claude-opus-8' } })
    expect(screen.getByTestId('effort-low')).toHaveAttribute('aria-checked', 'true')
    const body = await launch()
    expect(body.model).toBe('claude-opus-8')
    expect(body.effort).toBe('low')
  })

  it('keeps an explicit effort across a model change only while the new model supports it', async () => {
    await renderSheet({ models: LIVE })
    fireEvent.click(await screen.findByTestId('model-claude-opus-9'))
    fireEvent.click(screen.getByTestId('effort-max'))
    // Sonnet 9 has max too: the explicit choice stands.
    fireEvent.click(screen.getByTestId('model-claude-sonnet-9'))
    expect(screen.getByTestId('effort-max')).toHaveAttribute('aria-checked', 'true')
    // Opus 8 has no max: its own default is preselected instead.
    fireEvent.change(screen.getByTestId('model-more'), { target: { value: 'claude-opus-8' } })
    expect(screen.getByTestId('effort-low')).toHaveAttribute('aria-checked', 'true')
    expect(storage.getItem('blerg.launch.effort')).toBe('max')
  })

  it('hides effort for a model without effort levels and sends none', async () => {
    await renderSheet({ models: LIVE })
    fireEvent.click(await screen.findByTestId('model-claude-haiku-9'))
    expect(screen.queryByTestId('effort-row')).not.toBeInTheDocument()
    const body = await launch()
    expect(body.model).toBe('claude-haiku-9')
    expect(body).not.toHaveProperty('effort')
  })

  it('keeps the full id and effort on the available Agent session', async () => {
    await renderSheet({ models: LIVE })
    fireEvent.click(await screen.findByTestId('model-claude-opus-9'))
    fireEvent.click(screen.getByTestId('effort-xhigh'))
    const body = await launch()
    expect(body.kind).toBe('agent')
    expect(body.model).toBe('claude-opus-9')
    expect(body.effort).toBe('xhigh')
  })

  it('remembers the picked model and effort', async () => {
    await renderSheet({ models: LIVE })
    fireEvent.click(await screen.findByTestId('model-claude-opus-9'))
    fireEvent.click(screen.getByTestId('effort-low'))
    expect(storage.getItem('blerg.launch.model')).toBe('claude-opus-9')
    expect(storage.getItem('blerg.launch.effort')).toBe('low')
  })

  it('restores a remembered model and effort', async () => {
    storage.setItem('blerg.launch.model', 'claude-opus-9')
    storage.setItem('blerg.launch.effort', 'xhigh')
    await renderSheet({ models: LIVE })
    await waitFor(() => expect(screen.getByTestId('model-claude-opus-9')).toHaveAttribute('aria-pressed', 'true'))
    expect(screen.getByTestId('effort-xhigh')).toHaveAttribute('aria-checked', 'true')
  })

  it('treats a remembered pre-catalog alias as unset', async () => {
    storage.setItem('blerg.launch.model', 'opus')
    storage.setItem('blerg.launch.effort', 'ultra')
    await renderSheet({ models: LIVE })
    await waitFor(() => expect(screen.getByTestId('model-claude-sonnet-9')).toHaveAttribute('aria-pressed', 'true'))
    const body = await launch()
    expect(body.model).toBe('claude-sonnet-9')
    expect(body.effort).toBe('high')
  })

  it("shows and sends another engine's list the moment its source reports one — no engine special-casing", async () => {
    await renderSheet({
      models: LIVE,
      daemon: { available_engines: ['claude', 'codex'] },
      modelsByEngine: {
        codex: { source: 'live', models: [
          { id: 'gpt-9-codex', name: 'GPT-9 Codex', description: '', section: 'main', efforts: ['low', 'ultra'], default_effort: 'ultra' },
        ] },
      },
    })
    fireEvent.click(await screen.findByTestId('engine-codex'))
    await screen.findByTestId('model-gpt-9-codex')
    expect(screen.queryByTestId('model-claude-opus-9')).not.toBeInTheDocument()
    expect(screen.getByTestId('effort-ultra')).toHaveAttribute('aria-checked', 'true')
    fireEvent.click(screen.getByTestId('effort-low'))
    // Remembered under the engine's own key, never Claude's.
    expect(storage.getItem('blerg.launch.effort.codex')).toBe('low')
    expect(storage.getItem('blerg.launch.effort')).toBeNull()
    const body = await launch()
    expect(body.engine).toBe('codex')
    expect(body.model).toBe('gpt-9-codex')
    expect(body.effort).toBe('low')
  })

  it('sends neither model nor effort for another engine', async () => {
    await renderSheet({ models: LIVE, daemon: { available_engines: ['claude', 'codex'] } })
    fireEvent.click(await screen.findByTestId('engine-codex'))
    expect(screen.queryByTestId('effort-row')).not.toBeInTheDocument()
    const body = await launch()
    expect(body).not.toHaveProperty('model')
    expect(body).not.toHaveProperty('effort')
  })
})

describe('LaunchSheet — daemon-reported model lists (Codex, Hermes)', () => {
  let captureBody: { value?: Record<string, unknown> }

  const HERMES_EFFORTS = ['none', 'minimal', 'low', 'medium', 'high', 'xhigh', 'max', 'ultra']
  const CODEX_D1 = {
    source: 'daemon', daemon_id: 'd1', fetched_at: '2026-09-26T00:00:00Z',
    models: [
      { id: 'gpt-6-astra', name: 'GPT-6-Astra', description: '', section: 'main', efforts: ['low', 'medium', 'high', 'xhigh', 'max', 'ultra'], default_effort: 'low', effort_kind: 'reasoning' },
      { id: 'gpt-5.5', name: 'GPT-5.5', description: '', section: 'main', efforts: ['low', 'medium', 'high', 'xhigh'], default_effort: 'medium', effort_kind: 'reasoning' },
    ],
  }
  const HERMES_D1 = {
    source: 'daemon', daemon_id: 'd1', fetched_at: '2026-09-26T00:00:00Z',
    models: [
      { id: 'qwen3-30b', name: 'qwen3-30b', description: '65536-token context', section: 'main', efforts: HERMES_EFFORTS, effort_kind: 'reasoning' },
    ],
  }
  const NONE = { source: 'none', models: [], fetched_at: null }
  const CODEX_EFFORTS = ['none', 'minimal', 'low', 'medium', 'high', 'xhigh', 'max', 'ultra']

  beforeEach(() => {
    captureBody = {}
    useSessionStore.setState({ pendingSessionIds: {}, failedSessions: {} })
    vi.stubGlobal('localStorage', makeMemoryStorage())
  })

  afterEach(() => {
    vi.unstubAllGlobals()
  })

  async function renderSheet(opts?: Parameters<typeof buildFetchMock>[1]) {
    vi.stubGlobal('fetch', buildFetchMock(captureBody, {
      daemon: { available_engines: ['claude', 'codex', 'hermes'] }, ...opts,
    }))
    render(
      <MemoryRouter>
        <LaunchSheet open={true} onClose={vi.fn()} />
      </MemoryRouter>,
    )
    await screen.findByText('Repository')
    await waitFor(() => expect(screen.queryByText('Checking available engines…')).not.toBeInTheDocument())
  }

  async function launch() {
    fireEvent.click(screen.getByText('myrepo'))
    await waitFor(() => expect(screen.getByText(/Launch/)).not.toBeDisabled())
    fireEvent.click(screen.getByText(/Launch/))
    await waitFor(() => expect(captureBody.value).toBeDefined())
    return captureBody.value!
  }

  it('uses the cluster catalog and each model’s own efforts and default', async () => {
    const asked: string[] = []
    await renderSheet({
      clusterStatus: { configured: true, available_engines: ['codex'], git_configured: true },
      modelsByEngine: {
        'codex?runtime=cluster': { ...CODEX_D1, source: 'live', daemon_id: undefined },
      },
      modelRequests: asked,
    })
    await screen.findByTestId('model-gpt-6-astra')
    await waitFor(() => expect(asked).toContain('codex?runtime=cluster'))
    expect(screen.getByTestId('effort-low')).toHaveAttribute('aria-checked', 'true')
    fireEvent.click(screen.getByTestId('effort-ultra'))
    fireEvent.click(screen.getByTestId('model-gpt-5.5'))
    expect(screen.queryByTestId('effort-ultra')).not.toBeInTheDocument()
    expect(screen.getByTestId('effort-medium')).toHaveAttribute('aria-checked', 'true')
    const body = await launch()
    expect(body).toMatchObject({ runtime: 'cluster', model: 'gpt-5.5', effort: 'medium' })
  })

  it('preserves a model typed while the first cluster catalog request is pending', async () => {
    await renderSheet({ clusterStatus: { configured: true, available_engines: ['claude', 'codex'], git_configured: true } })
    const baseFetch = globalThis.fetch
    let answer!: (response: unknown) => void
    vi.stubGlobal('fetch', (url: string, init?: RequestInit) => url === '/api/models/codex?runtime=cluster'
      ? new Promise(resolve => { answer = resolve }) : baseFetch(url, init))
    fireEvent.click(await screen.findByTestId('engine-codex'))
    fireEvent.change(screen.getByTestId('model-free-text-input'), { target: { value: 'custom-model' } })
    await act(async () => answer({ ok: true, json: async () => ({ ...CODEX_D1, source: 'live' }) }))
    expect(screen.getByTestId('model-free-text-input')).toHaveValue('custom-model')
    const body = await launch()
    expect(body.model).toBe('custom-model')
  })

  it("asks the selected daemon for Codex's list and sends its model and effort", async () => {
    const asked: string[] = []
    await renderSheet({ modelsByEngine: { 'codex?daemon_id=d1': CODEX_D1 }, modelRequests: asked })
    fireEvent.click(await screen.findByTestId('engine-codex'))
    await screen.findByTestId('model-gpt-6-astra')
    expect(asked).toContain('codex?daemon_id=d1')
    expect(screen.getByTestId('model-gpt-6-astra')).toHaveAttribute('aria-pressed', 'true')
    expect(screen.getByTestId('effort-low')).toHaveAttribute('aria-checked', 'true')
    expect(screen.getByTestId('effort-row')).toHaveTextContent('Effort (reasoning)')
    // Codex's models all carry a default: no Auto.
    expect(screen.queryByTestId('effort-auto')).not.toBeInTheDocument()
    expect(screen.queryByTestId('model-free-text')).not.toBeInTheDocument()
    fireEvent.click(screen.getByTestId('effort-ultra'))
    const body = await launch()
    expect(body.engine).toBe('codex')
    expect(body.model).toBe('gpt-6-astra')
    expect(body.effort).toBe('ultra')
  })

  it('offers Hermes an Auto effort, preselected, that sends no effort', async () => {
    await renderSheet({ modelsByEngine: { 'hermes?daemon_id=d1': HERMES_D1 } })
    fireEvent.click(await screen.findByTestId('engine-hermes'))
    await screen.findByTestId('model-qwen3-30b')
    expect(screen.getByTestId('effort-auto')).toHaveAttribute('aria-checked', 'true')
    for (const e of HERMES_EFFORTS) expect(screen.getByTestId(`effort-${e}`)).toHaveAttribute('aria-checked', 'false')
    fireEvent.click(screen.getByTestId('effort-minimal'))
    expect(screen.getByTestId('effort-auto')).toHaveAttribute('aria-checked', 'false')
    fireEvent.click(screen.getByTestId('effort-auto'))
    expect(screen.getByTestId('effort-auto')).toHaveAttribute('aria-checked', 'true')
    const body = await launch()
    expect(body.engine).toBe('hermes')
    expect(body.model).toBe('qwen3-30b')
    expect(body).not.toHaveProperty('effort')
  })

  it('sends an explicit Hermes reasoning level', async () => {
    await renderSheet({ modelsByEngine: { 'hermes?daemon_id=d1': HERMES_D1 } })
    fireEvent.click(await screen.findByTestId('engine-hermes'))
    fireEvent.click(await screen.findByTestId('effort-none'))
    const body = await launch()
    expect(body.effort).toBe('none')
  })

  it('with no list reported, offers a free-text model name — sent only when valid — with an Auto-first effort', async () => {
    await renderSheet({ modelsByEngine: { codex: { ...NONE, engine_efforts: CODEX_EFFORTS } } })
    fireEvent.click(await screen.findByTestId('engine-codex'))
    const input = await screen.findByTestId('model-free-text-input')
    expect(screen.queryByTestId('model-picker')).not.toBeInTheDocument()
    // The engine's allowlist, Auto preselected.
    expect(screen.getByTestId('effort-auto')).toHaveAttribute('aria-checked', 'true')
    for (const e of CODEX_EFFORTS) expect(screen.getByTestId(`effort-${e}`)).toHaveAttribute('aria-checked', 'false')
    fireEvent.click(screen.getByText('myrepo'))

    fireEvent.change(input, { target: { value: '--yolo' } })
    expect(screen.getByTestId('model-free-text-invalid')).toBeInTheDocument()
    expect(screen.getByText(/Launch/).closest('button')).toBeDisabled()

    fireEvent.change(input, { target: { value: 'gpt-5.5' } })
    expect(screen.queryByTestId('model-free-text-invalid')).not.toBeInTheDocument()
    fireEvent.click(screen.getByTestId('effort-minimal'))
    await waitFor(() => expect(screen.getByText(/Launch/)).not.toBeDisabled())
    fireEvent.click(screen.getByText(/Launch/))
    await waitFor(() => expect(captureBody.value).toBeDefined())
    expect(captureBody.value!.model).toBe('gpt-5.5')
    expect(captureBody.value!.effort).toBe('minimal')
  })

  it('with no list and nothing typed, sends no model and (Auto) no effort', async () => {
    await renderSheet({ modelsByEngine: { hermes: { ...NONE, engine_efforts: HERMES_EFFORTS } } })
    fireEvent.click(await screen.findByTestId('engine-hermes'))
    await screen.findByTestId('model-free-text-input')
    expect(screen.getByTestId('effort-auto')).toHaveAttribute('aria-checked', 'true')
    const body = await launch()
    expect(body).not.toHaveProperty('model')
    expect(body).not.toHaveProperty('effort')
  })

  it('never asks for a list without the daemon while the daemon list is still loading', async () => {
    const asked: string[] = []
    const storage = makeMemoryStorage()
    storage.setItem('blerg.launch.engine', 'codex') // codex from the first render
    vi.stubGlobal('localStorage', storage)
    await renderSheet({ modelsByEngine: { 'codex?daemon_id=d1': CODEX_D1, codex: CODEX_D1 }, modelRequests: asked })
    await screen.findByTestId('model-gpt-6-astra')
    expect(asked.filter(a => a.startsWith('codex'))).toEqual(['codex?daemon_id=d1'])
  })

  it("drops a daemon's list — and the typed name — when switching to the cluster", async () => {
    const asked: string[] = []
    await renderSheet({
      clusterStatus: { configured: true, available_engines: ['claude', 'codex'], git_configured: true },
      // With or without a daemon the server has d1's list to give.
      modelsByEngine: { 'codex?daemon_id=d1': CODEX_D1, codex: { ...CODEX_D1, engine_efforts: CODEX_EFFORTS } },
      modelRequests: asked,
    })
    // On the daemon first: its list shows (so the negative check below can fail).
    fireEvent.click(screen.getByTestId('runtime-docker'))
    fireEvent.click(await screen.findByTestId('engine-codex'))
    fireEvent.click(await screen.findByTestId('model-gpt-5.5'))
    // Then the cluster: no daemon, so no daemon's list — the free-text box,
    // empty (the list pick is not carried into it).
    fireEvent.click(screen.getByTestId('runtime-cluster'))
    const input = await screen.findByTestId('model-free-text-input')
    expect(screen.queryByTestId('model-gpt-6-astra')).not.toBeInTheDocument()
    expect(screen.queryByTestId('model-gpt-5.5')).not.toBeInTheDocument()
    expect((input as HTMLInputElement).value).toBe('')
    await waitFor(() => expect(asked).toContain('codex?runtime=cluster'))
    // Typed on the cluster, then back to the daemon and back again: cleared.
    fireEvent.change(input, { target: { value: 'gpt-typed' } })
    fireEvent.click(screen.getByTestId('runtime-docker'))
    await screen.findByTestId('model-gpt-5.5')
    fireEvent.click(screen.getByTestId('runtime-cluster'))
    expect(((await screen.findByTestId('model-free-text-input')) as HTMLInputElement).value).toBe('')
  })
})

// A daemon runtime (Local sandbox here, the default with a sandbox image) can
// launch on a repository nobody listed or checked out: typed as owner/name,
// or pasted as a URL.
describe('LaunchSheet — clone a named repository onto a daemon', () => {
  let captureBody: { value?: Record<string, unknown> }

  beforeEach(() => {
    captureBody = {}
    useSessionStore.setState({ pendingSessionIds: {}, failedSessions: {} })
    vi.stubGlobal('localStorage', makeMemoryStorage())
  })

  afterEach(() => {
    vi.unstubAllGlobals()
  })

  async function renderDaemon(opts?: Parameters<typeof buildFetchMock>[1]) {
    vi.stubGlobal('fetch', buildFetchMock(captureBody, {
      myCreds: { engines: ['claude'], git: true, git_providers: ['github'] },
      ...opts,
      daemon: { clone_from: true, ...opts?.daemon },
    }))
    render(
      <MemoryRouter>
        <LaunchSheet open={true} onClose={vi.fn()} />
      </MemoryRouter>,
    )
    await screen.findByText('Repository')
    await waitFor(() => expect(screen.queryByText('Checking available engines…')).not.toBeInTheDocument())
    expect(screen.getByTestId('runtime-docker')).toHaveAttribute('aria-checked', 'true')
  }

  function type(text: string) {
    fireEvent.change(screen.getByPlaceholderText(/Search repos/), { target: { value: text } })
  }

  async function launch() {
    await waitFor(() => expect(screen.getByText(/Launch/)).not.toBeDisabled())
    fireEvent.click(screen.getByText(/Launch/))
    await waitFor(() => expect(captureBody.value).toBeDefined())
    return captureBody.value!
  }

  it('offers a typed public owner/name and sends it as a named clone on GitHub', async () => {
    await renderDaemon()
    type('torvalds/linux')
    const option = screen.getByTestId('free-text-repo')
    expect(option).toHaveTextContent('Use torvalds/linux')
    expect(option).toHaveTextContent('clone this repository onto workstation')
    fireEvent.click(option)
    expect(screen.getByTestId('clone-plan')).toHaveTextContent('Will clone torvalds/linux to /repos/linux')
    expect(screen.queryByTestId('clone-folder-collision')).not.toBeInTheDocument()
    const body = await launch()
    expect(body).toMatchObject({ repo: 'torvalds/linux', provider: 'github', clone: true, runtime: 'docker', daemon_id: 'd1' })
    expect(body.git_url).toBeUndefined()
    expect(body.new_repo).toBeUndefined()
  })

  it('reads the provider off a pasted URL and sends the URL for the server to parse', async () => {
    await renderDaemon()
    type('https://gitlab.com/grp/tool.git')
    const option = screen.getByTestId('free-text-repo')
    expect(option).toHaveTextContent('Use grp/tool')
    expect(screen.getByTestId('free-text-provider')).toHaveTextContent('on GitLab')
    // A URL names its host: no provider picker to contradict it.
    expect(screen.queryByTestId('free-text-provider-github')).not.toBeInTheDocument()
    fireEvent.click(option)
    const body = await launch()
    expect(body).toMatchObject({ git_url: 'https://gitlab.com/grp/tool.git', clone: true })
    expect(body.repo).toBeUndefined()
    expect(body.provider).toBeUndefined()
  })

  it('accepts an scp-style remote too', async () => {
    await renderDaemon()
    type('git@github.com:octo/tiny.git')
    expect(screen.getByTestId('free-text-provider')).toHaveTextContent('on GitHub')
    fireEvent.click(screen.getByTestId('free-text-repo'))
    expect(screen.getByTestId('clone-plan')).toHaveTextContent('/repos/tiny')
    expect((await launch()).git_url).toBe('git@github.com:octo/tiny.git')
  })

  it('lets a bare owner/name be read on GitLab instead', async () => {
    await renderDaemon({ myCreds: { engines: ['claude'], git: true, git_providers: ['gitlab'] } })
    type('grp/tool')
    fireEvent.click(screen.getByTestId('free-text-provider-gitlab'))
    expect(screen.getByTestId('free-text-provider-gitlab')).toHaveAttribute('aria-checked', 'true')
    const body = await launch()
    expect(body).toMatchObject({ repo: 'grp/tool', provider: 'gitlab', clone: true })
  })

  it('advises — never blocks — when there is no token for the provider', async () => {
    await renderDaemon({ myCreds: { engines: ['claude'], git: true, git_providers: ['github'] } })
    type('https://gitlab.com/grp/private-tool')
    fireEvent.click(screen.getByTestId('free-text-repo'))
    expect(screen.getByTestId('clone-git-advisory')).toHaveTextContent('You have no GitLab token')
    expect(screen.getByTestId('clone-git-advisory').querySelector('a')).toHaveAttribute('href', `${coreOrigin()}/settings`)
    await waitFor(() => expect(screen.getByText(/Launch/).closest('button')).not.toBeDisabled())
    expect((await launch()).git_url).toBe('https://gitlab.com/grp/private-tool')
  })

  it('shows no advisory while personal credentials are unknown', async () => {
    await renderDaemon({ myCreds: 'fail' })
    type('torvalds/linux')
    fireEvent.click(screen.getByTestId('free-text-repo'))
    expect(screen.queryByTestId('clone-git-advisory')).not.toBeInTheDocument()
  })

  it('warns that an unrelated same-named folder is left alone and clones beside it', async () => {
    await renderDaemon({
      extraRepos: [{ name: 'linux', full_name: 'someone/linux', remote: 'someone/linux', provider: 'github', checked_out: ['workstation'], is_local: true, cloneable: true }],
    })
    type('torvalds/linux')
    fireEvent.click(screen.getByTestId('free-text-repo'))
    expect(screen.getByTestId('clone-folder-collision')).toHaveTextContent('/repos/linux on workstation is a different repository')
    expect(screen.getByTestId('clone-plan')).toHaveTextContent('Will clone torvalds/linux to /repos/torvalds-linux')
    expect((await launch()).repo).toBe('torvalds/linux')
  })

  it('refuses when both candidate folders hold other repositories', async () => {
    await renderDaemon({
      extraRepos: [
        { name: 'linux', full_name: 'linux', checked_out: ['workstation'], is_local: true, cloneable: false },
        { name: 'torvalds-linux', full_name: 'x/y', remote: 'x/y', provider: 'github', checked_out: ['workstation'], is_local: true, cloneable: true },
      ],
    })
    type('torvalds/linux')
    fireEvent.click(screen.getByTestId('free-text-repo'))
    expect(screen.getByTestId('launch-blocked-reason')).toHaveTextContent('already hold other repositories')
    expect(screen.getByText(/Launch/).closest('button')).toBeDisabled()
  })

  it('says the repository is already there when a folder on this daemon is it', async () => {
    await renderDaemon({
      extraRepos: [{ name: 'linux', full_name: 'torvalds/linux', remote: 'torvalds/linux', provider: 'github', checked_out: ['workstation'], is_local: true, cloneable: true }],
    })
    type('https://github.com/torvalds/linux')
    fireEvent.click(screen.getByTestId('free-text-repo'))
    expect(screen.getByTestId('clone-plan')).toHaveTextContent('Already on workstation at /repos/linux')
    expect(screen.queryByTestId('clone-git-advisory')).not.toBeInTheDocument()
    expect(screen.getByText('Launch Workspace')).toBeInTheDocument()
  })

  it('does not offer a named clone for text that is not a repository', async () => {
    await renderDaemon()
    type('just-a-folder')
    expect(screen.queryByTestId('free-text-repo')).not.toBeInTheDocument()
    type('https://example.com/a/b')
    expect(screen.queryByTestId('free-text-repo')).not.toBeInTheDocument()
    // New folder is still there for a plain name.
    expect(screen.getByTestId('new-folder-option')).toBeInTheDocument()
  })

  it('blocks with a reason on a daemon too old to clone by name', async () => {
    await renderDaemon({ daemon: { clone_from: false } })
    type('torvalds/linux')
    fireEvent.click(screen.getByTestId('free-text-repo'))
    expect(screen.getByTestId('launch-blocked-reason')).toHaveTextContent("can't clone a repository by name yet")
    expect(screen.getByText(/Launch/).closest('button')).toBeDisabled()
  })

  it('clones a listed repository that is not on this daemon as a named clone', async () => {
    await renderDaemon({
      extraRepos: [{ name: 'lab-tool', full_name: 'example-group/lab-tool', provider: 'gitlab', checked_out: [] }],
    })
    fireEvent.click(screen.getByText('lab-tool'))
    expect(screen.getByTestId('clone-plan')).toHaveTextContent('Will clone example-group/lab-tool to /repos/lab-tool')
    const body = await launch()
    expect(body).toMatchObject({ repo: 'example-group/lab-tool', provider: 'gitlab', clone: true })
  })

  it('says on This machine that the token is not used there, and not in Local sandbox', async () => {
    await renderDaemon({ myCreds: { engines: ['claude'], git: true, git_providers: ['github'] } })
    type('acme/private-app')
    fireEvent.click(screen.getByTestId('free-text-repo'))
    // Local sandbox (the default here): the token is used, inside the container.
    expect(screen.queryByTestId('clone-host-token-note')).not.toBeInTheDocument()
    fireEvent.click(screen.getByTestId('runtime-daemon'))
    expect(screen.getByTestId('clone-host-token-note')).toHaveTextContent("On This machine your GitHub token isn't used")
    expect(screen.getByTestId('clone-host-token-note')).toHaveTextContent('pick Local sandbox')
    // Advisory, not a block: a public repository still clones there.
    fireEvent.click(screen.getByTestId('agent-ack'))
    await waitFor(() => expect(screen.getByText(/Launch/).closest('button')).not.toBeDisabled())
  })

  it('says nothing about the host token on a daemon whose owner allows it', async () => {
    await renderDaemon({ daemon: { allow_host_credential_clone: true } })
    type('acme/private-app')
    fireEvent.click(screen.getByTestId('free-text-repo'))
    fireEvent.click(screen.getByTestId('runtime-daemon'))
    expect(screen.queryByTestId('clone-host-token-note')).not.toBeInTheDocument()
  })

  it('keeps a checked-out folder a plain folder launch', async () => {
    await renderDaemon()
    fireEvent.click(screen.getByText('myrepo'))
    const body = await launch()
    expect(body.repo).toBe('myrepo')
    expect(body.clone).toBeUndefined()
    expect(body.provider).toBeUndefined()
  })
})

// ─── No repository: the default pick ────────────────────────────────────────

describe('LaunchSheet — No repository', () => {
  let captureBody: { value?: Record<string, unknown> }

  beforeEach(() => {
    captureBody = {}
    useSessionStore.setState({ pendingSessionIds: {}, failedSessions: {} })
    vi.stubGlobal('localStorage', makeMemoryStorage())
    // Pins the scratch folder's random part: 8 bytes of 0x80.
    vi.spyOn(crypto, 'getRandomValues').mockImplementation(<T extends ArrayBufferView | null>(arr: T): T => {
      if (arr instanceof Uint8Array) arr.fill(0x80)
      return arr
    })
  })

  afterEach(() => {
    vi.unstubAllGlobals()
    vi.restoreAllMocks()
  })

  const SCRATCH = '.scratch-session-8080808080808080'

  async function renderSheet(opts?: Parameters<typeof buildFetchMock>[1]) {
    vi.stubGlobal('fetch', buildFetchMock(captureBody, opts))
    render(
      <MemoryRouter>
        <LaunchSheet open={true} onClose={vi.fn()} />
      </MemoryRouter>,
    )
    await screen.findByText('Repository')
    await waitFor(() => expect(screen.queryByText('Checking available engines…')).not.toBeInTheDocument())
  }

  async function launch() {
    const button = screen.getByText('Launch Workspace').closest('button')!
    expect(button).not.toBeDisabled()
    fireEvent.click(button)
    await waitFor(() => expect(captureBody.value).toBeDefined())
    return captureBody.value!
  }

  it('is the first entry in the repository list and selected when the sheet opens', async () => {
    await renderSheet()
    const list = screen.getByTestId('repo-list')
    const option = screen.getByTestId('no-repo-option')
    expect(list.firstElementChild).toBe(option)
    expect(option).toHaveAttribute('aria-selected', 'true')
    expect(option).toHaveTextContent('No repository')
  })

  it('stays in the list whatever is typed, and picking a repo deselects it', async () => {
    await renderSheet()
    fireEvent.change(screen.getByPlaceholderText(/Search repos/), { target: { value: 'zzz-no-match' } })
    expect(screen.getByTestId('no-repo-option')).toBeInTheDocument()
    fireEvent.change(screen.getByPlaceholderText(/Search repos/), { target: { value: '' } })
    fireEvent.click(screen.getByText('myrepo'))
    expect(screen.getByTestId('no-repo-option')).toHaveAttribute('aria-selected', 'false')
    expect(screen.queryByTestId('no-repo-plan')).not.toBeInTheDocument()
    fireEvent.click(screen.getByTestId('no-repo-option'))
    expect(screen.getByTestId('no-repo-option')).toHaveAttribute('aria-selected', 'true')
  })

  it('launches on the Local sandbox with zero extra input, naming the scratch folder it showed', async () => {
    await renderSheet()
    expect(screen.getByTestId('runtime-docker')).toHaveAttribute('aria-checked', 'true')
    expect(screen.getByTestId('no-repo-plan')).toHaveTextContent(
      `Keeps your files in /repos/${SCRATCH}.`,
    )
    const body = await launch()
    expect(body.no_repo).toBe(true)
    expect(body.scratch_folder).toBe(SCRATCH)
    expect(body.daemon_id).toBe('d1')
    expect(body.runtime).toBe('docker')
    for (const k of ['repo', 'provider', 'git_url', 'clone', 'new_repo']) {
      expect(body[k]).toBeUndefined()
    }
  })

  it('launches on This machine with only the runtime acknowledgement', async () => {
    await renderSheet({ daemon: { sandbox_available: false, repos_root: '/home/dev/code', discovery_version: 1, workspace_capabilities: { manifest_version: 2, linux_host: true } } })
    expect(screen.getByTestId('runtime-daemon')).toHaveAttribute('aria-checked', 'true')
    expect(screen.getByTestId('no-repo-plan')).toHaveTextContent(
      `Keeps your files in /home/dev/code/${SCRATCH}.`,
    )
    fireEvent.click(screen.getByTestId('agent-ack'))
    const body = await launch()
    expect(body).toMatchObject({ no_repo: true, scratch_folder: SCRATCH, runtime: 'daemon', daemon_id: 'd1' })
    expect(body.initialize_git).toBe(true)
  })

  it('can keep a host scratch folder without Git', async () => {
    await renderSheet({ daemon: { sandbox_available: false, discovery_version: 1, workspace_capabilities: { manifest_version: 2, linux_host: true } } })
    const initialize = screen.getByRole('checkbox', { name: 'Initialize a Git repository here' })
    expect(initialize).toBeChecked()
    fireEvent.click(initialize)
    fireEvent.click(screen.getByTestId('agent-ack'))
    const body = await launch()
    expect(body.initialize_git).toBeUndefined()
    expect(body.no_repo).toBe(true)
  })

  it('launches on the cluster with zero extra input and never claims a path', async () => {
    await renderSheet({ clusterStatus: CLUSTER_ON, myCreds: { engines: ['claude'], git: false } })
    expect(screen.getByTestId('runtime-cluster')).toHaveAttribute('aria-checked', 'true')
    const plan = screen.getByTestId('no-repo-plan')
    expect(plan).toHaveTextContent("Uses an empty workspace that is deleted when the pod ends.")
    expect(plan.textContent).not.toMatch(/\/|\.scratch|folder/)
    expect(screen.queryByTestId('scratch-rename')).not.toBeInTheDocument()
    // Nothing is cloned, so the no-git-credential warning does not apply.
    expect(screen.queryByTestId('cluster-git-warning')).not.toBeInTheDocument()
    const body = await launch()
    expect(body.no_repo).toBe(true)
    expect(body.runtime).toBe('cluster')
    expect(body.initialize_git).toBeUndefined()
    expect(screen.queryByRole('checkbox', { name: 'Initialize a Git repository here' })).toBeNull()
    expect(body.scratch_folder).toBeUndefined()
    expect(body.repo).toBeUndefined()
  })

  it('shows the cluster git warning again once a repository is picked', async () => {
    await renderSheet({ clusterStatus: CLUSTER_ON, myCreds: { engines: ['claude'], git: false } })
    fireEvent.click(screen.getByText('myrepo'))
    expect(screen.getByTestId('cluster-git-warning')).toBeInTheDocument()
  })

  it('shows no clone, collision or provider notes for No repository', async () => {
    await renderSheet({ myCreds: { engines: ['claude'], git: false } })
    for (const id of ['clone-plan', 'clone-folder-collision', 'clone-host-token-note', 'clone-git-advisory', 'cluster-repo-unresolved', 'launch-blocked-reason']) {
      expect(screen.queryByTestId(id)).not.toBeInTheDocument()
    }
    fireEvent.click(screen.getByTestId('runtime-daemon'))
    for (const id of ['clone-plan', 'clone-host-token-note', 'clone-git-advisory']) {
      expect(screen.queryByTestId(id)).not.toBeInTheDocument()
    }
  })

  it('renames the scratch folder, updating the preview live, and blocks an invalid name', async () => {
    await renderSheet()
    fireEvent.click(screen.getByTestId('scratch-rename'))
    const input = screen.getByTestId('scratch-name-input')
    expect(input).toHaveValue('session-8080808080808080')
    fireEvent.change(input, { target: { value: 'my-notes' } })
    expect(screen.getByTestId('no-repo-plan')).toHaveTextContent('Keeps your files in /repos/.scratch-my-notes.')
    fireEvent.change(input, { target: { value: '../escape' } })
    expect(screen.getByText('Launch Workspace').closest('button')).toBeDisabled()
    expect(screen.getByTestId('launch-blocked-reason')).toHaveTextContent('must be 1-64 letters, digits')
    fireEvent.change(input, { target: { value: 'my-notes' } })
    const body = await launch()
    expect(body.scratch_folder).toBe('.scratch-my-notes')
  })

  it("follows the daemon's repos folder in the preview", async () => {
    await renderSheet({
      daemons: [
        { id: 'd1', name: 'alpha', mode: 'local', repos_root: '/repos/a', status: 'connected', sandbox_available: true },
        { id: 'd2', name: 'beta', mode: 'local', repos_root: '/repos/b', status: 'connected', sandbox_available: true },
      ],
    })
    expect(screen.getByTestId('no-repo-plan')).toHaveTextContent(`/repos/a/${SCRATCH}`)
    fireEvent.click(screen.getByTestId('daemon-d2'))
    expect(screen.getByTestId('no-repo-plan')).toHaveTextContent(`/repos/b/${SCRATCH}`)
  })
})

describe('LaunchSheet MCP servers', () => {
  let captureBody: { value?: Record<string, unknown> }
  const MCP = {
    mcpConnections: [{ id: 'c1', name: 'calendar', url: 'https://x/mcp', auth_kind: 'static', status: 'ok', default_tools: {} }],
    mcpTools: [
      { name: 'read', description: 'reads', hash: 'h-read', annotations: { readOnlyHint: true } },
      { name: 'send', description: 'sends', hash: 'h-send' },
    ],
  }

  beforeEach(() => {
    captureBody = {}
    useSessionStore.setState({ pendingSessionIds: {}, failedSessions: {} })
    vi.stubGlobal('localStorage', makeMemoryStorage())
  })
  afterEach(() => {
    vi.unstubAllGlobals()
  })

  async function renderSheet(opts?: Parameters<typeof buildFetchMock>[1]) {
    vi.stubGlobal('fetch', buildFetchMock(captureBody, { ...MCP, ...opts }))
    render(
      <MemoryRouter>
        <LaunchSheet open={true} onClose={vi.fn()} />
      </MemoryRouter>,
    )
    await screen.findByText('Repository')
    await waitFor(() => expect(screen.queryByText('Checking available engines…')).not.toBeInTheDocument())
    const connections = screen.queryByText(/Choose connections/)
    if (connections) fireEvent.click(connections)
  }

  async function launch() {
    fireEvent.click(screen.getByText('myrepo'))
    await waitFor(() => expect(screen.getByText(/Launch/)).not.toBeDisabled())
    fireEvent.click(screen.getByText(/Launch/))
    await waitFor(() => expect(captureBody.value).toBeDefined())
    return captureBody.value!
  }

  it('sends no mcp when nothing is selected, even with connections available', async () => {
    await renderSheet()
    const box = await screen.findByRole('checkbox', { name: 'calendar' })
    expect((box as HTMLInputElement).checked).toBe(false)
    const body = await launch()
    expect('mcp' in body).toBe(false)
  })

  it('offers Codex connections on an updated sandbox daemon', async () => {
    await renderSheet({ daemon: { codex_restricted: true } })
    fireEvent.click(screen.getByTestId('runtime-docker'))
    fireEvent.click(await screen.findByTestId('engine-codex'))
    expect(await screen.findByTestId('mcp-picker')).toBeInTheDocument()
  })

  it('sends no mcp for a checked connection with every tool off', async () => {
    await renderSheet()
    fireEvent.click(await screen.findByRole('checkbox', { name: 'calendar' }))
    fireEvent.click(await screen.findByTestId('mcp-customize-calendar'))
    await screen.findByTestId('mcp-tool-calendar-read')
    const body = await launch()
    expect('mcp' in body).toBe(false)
  })

  it('sends mcp with each chosen tool and the hash the picker saw', async () => {
    await renderSheet()
    fireEvent.click(await screen.findByRole('checkbox', { name: 'calendar' }))
    fireEvent.click(await screen.findByTestId('mcp-customize-calendar'))
    await screen.findByTestId('mcp-tool-calendar-read')
    fireEvent.change(screen.getByLabelText('calendar read mode'), { target: { value: 'allow' } })
    // A session with connections is private to the person, and keeps its tools.
    expect(screen.getByTestId('launch-mcp-private')).toHaveTextContent(/private to you/)
    const body = await launch()
    expect(body.mcp).toEqual([{ connection: 'c1', tools: { read: { mode: 'allow', hash: 'h-read' } } }])
  })

  it('offers the picker on the cluster pod and the local sandbox, and explains its absence on the host and for other engines', async () => {
    await renderSheet({ clusterStatus: CLUSTER_ON, myCreds: { engines: ['claude'], git: true } })
    expect(await screen.findByTestId('mcp-picker')).toBeInTheDocument()
    fireEvent.click(screen.getByTestId('runtime-docker'))
    expect(await screen.findByTestId('mcp-picker')).toBeInTheDocument()
    fireEvent.click(screen.getByTestId('runtime-daemon'))
    expect(screen.queryByTestId('mcp-picker')).toBeNull()
    expect(screen.getByTestId('launch-mcp-unavailable')).toHaveTextContent(/not on this machine unsandboxed/)
    fireEvent.click(screen.getByTestId('runtime-docker'))
    fireEvent.click(await screen.findByTestId('engine-codex'))
    expect(screen.queryByTestId('mcp-picker')).toBeNull()
    expect(screen.getByTestId('launch-mcp-unavailable')).toBeInTheDocument()
  })

  it('does not send a selection made earlier once the runtime cannot carry it', async () => {
    await renderSheet()
    fireEvent.click(await screen.findByRole('checkbox', { name: 'calendar' }))
    fireEvent.click(await screen.findByTestId('mcp-customize-calendar'))
    await screen.findByTestId('mcp-tool-calendar-read')
    fireEvent.change(screen.getByLabelText('calendar read mode'), { target: { value: 'allow' } })
    fireEvent.click(screen.getByTestId('runtime-daemon'))
    fireEvent.click(screen.getByLabelText(/I understand/))
    const body = await launch()
    expect(body.runtime).toBe('daemon')
    expect('mcp' in body).toBe(false)
  })
})

// The sheet opens at once from what it last knew (lib/launchCache) and
// refreshes underneath; on a cold start it waits for daemons and cluster
// status only, never for the repository list.
describe('LaunchSheet — opens from what it last knew', () => {
  let captureBody: { value?: Record<string, unknown> }
  const realNow = launchClock.now
  const TWO_DAEMONS = [
    { id: 'd1', name: 'alpha', mode: 'local', repos_root: '/repos', status: 'connected', sandbox_available: true },
    { id: 'd2', name: 'beta', mode: 'local', repos_root: '/repos', status: 'connected', sandbox_available: true },
  ]

  beforeEach(() => {
    captureBody = {}
    useSessionStore.setState({ pendingSessionIds: {}, failedSessions: {} })
    vi.stubGlobal('localStorage', makeMemoryStorage())
  })
  afterEach(() => {
    launchClock.now = realNow
    vi.unstubAllGlobals()
  })

  // prime fills the cache as an earlier open would have, then moves the
  // clock past FRESH_MS so the next open refreshes every part.
  async function prime(opts?: Parameters<typeof buildFetchMock>[1]) {
    vi.stubGlobal('fetch', buildFetchMock({}, opts))
    await Promise.all([fetchRepos(), fetchDaemons(), fetchCluster(), fetchCreds()])
    const later = Date.now() + 60_000
    launchClock.now = () => later
  }

  // holdFetch answers like buildFetchMock, except that the held URLs wait
  // until released.
  function holdFetch(held: string[], opts?: Parameters<typeof buildFetchMock>[1]) {
    const base = buildFetchMock(captureBody, opts)
    const releases = new Map<string, () => void>()
    const gates = new Map(held.map(u => [u, new Promise<void>(r => releases.set(u, r))]))
    const fn = vi.fn((url: string, init?: RequestInit) => {
      const gate = gates.get(url)
      return gate ? gate.then(() => base(url, init)) : base(url, init)
    })
    vi.stubGlobal('fetch', fn)
    return { fn, release: (url: string) => releases.get(url)!() }
  }

  function renderSheet() {
    render(
      <MemoryRouter>
        <LaunchSheet open={true} onClose={vi.fn()} />
      </MemoryRouter>,
    )
  }

  const launchButton = () => screen.getByRole('button', { name: /Launch/ })

  it('shows the body from the cache before any request answers, and enables Launch once the daemon is confirmed', async () => {
    await prime()
    const { release } = holdFetch(['/api/repos', '/api/daemons', '/api/cluster/status', '/api/me/credentials'])
    renderSheet()
    // At once: no "Loading...", the cached list, the cached defaults.
    expect(screen.queryByText('Loading...')).not.toBeInTheDocument()
    expect(screen.getByText('Repository')).toBeInTheDocument()
    expect(screen.getByText('myrepo')).toBeInTheDocument()
    expect(screen.getByTestId('runtime-docker')).toHaveAttribute('aria-checked', 'true')
    expect(screen.getByTestId('launch-refreshing')).toHaveTextContent('Refreshing repositories, daemons, cluster, credentials')
    // The daemon is only what the cache says: Launch waits for a fresh list.
    expect(launchButton()).toBeDisabled()
    expect(screen.getByTestId('launch-blocked-reason')).toHaveTextContent('Checking that workstation is still connected')

    release('/api/daemons')
    await waitFor(() => expect(launchButton()).toBeEnabled())
    expect(screen.queryByTestId('launch-blocked-reason')).not.toBeInTheDocument()
    expect(screen.getByTestId('launch-refreshing')).not.toHaveTextContent('daemons')
    release('/api/repos')
    release('/api/cluster/status')
    release('/api/me/credentials')
    await waitFor(() => expect(screen.queryByTestId('launch-refreshing')).not.toBeInTheDocument())
  })

  it('on a cold start shows the body once daemons and cluster answer, with a skeleton until the repositories stream in', async () => {
    const { release } = holdFetch(['/api/repos'])
    renderSheet()
    expect(screen.getByText('Loading...')).toBeInTheDocument()
    await screen.findByText('Repository')
    await waitFor(() => expect(screen.queryByText('Checking available engines…')).not.toBeInTheDocument())
    expect(screen.getAllByTestId('repos-skeleton')).toHaveLength(3)
    expect(screen.queryByText('myrepo')).not.toBeInTheDocument()
    expect(screen.queryByTestId('repos-empty-hint')).not.toBeInTheDocument()
    // Nothing waits on the list: No repository launches right away.
    await waitFor(() => expect(launchButton()).toBeEnabled())

    release('/api/repos')
    await screen.findByText('myrepo')
    expect(screen.queryByTestId('repos-skeleton')).not.toBeInTheDocument()
  })

  it("keeps the person's runtime pick when a late refresh makes it impossible, and corrects only a default", async () => {
    await prime({ clusterStatus: CLUSTER_ON })
    const { release } = holdFetch(['/api/daemons'], { clusterStatus: CLUSTER_ON, daemons: [] })
    renderSheet()
    expect(screen.getByTestId('runtime-cluster')).toHaveAttribute('aria-checked', 'true')
    fireEvent.click(screen.getByTestId('runtime-docker'))
    // The daemon is gone by the time the list answers: the pick stays, and
    // Launch says why it cannot go.
    release('/api/daemons')
    await waitFor(() => expect(screen.getByTestId('launch-blocked-reason')).toHaveTextContent(NO_DAEMON_REASON))
    expect(screen.getByTestId('runtime-docker')).toHaveAttribute('aria-checked', 'true')
    expect(launchButton()).toBeDisabled()
  })

  it('moves a default runtime that a refresh made impossible', async () => {
    await prime()
    const { release } = holdFetch(['/api/daemons'], { clusterStatus: CLUSTER_ON, daemons: [] })
    renderSheet()
    expect(screen.getByTestId('runtime-docker')).toHaveAttribute('aria-checked', 'true')
    release('/api/daemons')
    await waitFor(() => expect(screen.getByTestId('runtime-cluster')).toHaveAttribute('aria-checked', 'true'))
    await waitFor(() => expect(launchButton()).toBeEnabled())
  })

  it('disables Launch, saying so, when the picked daemon is gone from the fresh list', async () => {
    await prime({ daemons: TWO_DAEMONS })
    const { release } = holdFetch(['/api/daemons'], { daemons: [TWO_DAEMONS[0]] })
    renderSheet()
    fireEvent.click(screen.getByTestId('daemon-d2'))
    expect(screen.getByTestId('launch-blocked-reason')).toHaveTextContent('Checking that beta is still connected')
    release('/api/daemons')
    await waitFor(() => expect(screen.getByTestId('launch-blocked-reason')).toHaveTextContent('beta is no longer connected'))
    expect(launchButton()).toBeDisabled()
    // Picking one that is still there clears it.
    fireEvent.click(screen.getByTestId('daemon-d1'))
    expect(screen.queryByTestId('launch-blocked-reason')).not.toBeInTheDocument()
    await waitFor(() => expect(launchButton()).toBeEnabled())
  })

  it('uses scoped engine availability rather than stale credential metadata', async () => {
    const CREDS = { engines: [], git: true, git_providers: ['github'] }
    const CLUSTER_CODEX_ONLY = { configured: true, available_engines: ['codex'], git_configured: false }
    await prime({ clusterStatus: CLUSTER_CODEX_ONLY, myCreds: CREDS })
    const { release } = holdFetch(['/api/me/credentials'], { clusterStatus: CLUSTER_CODEX_ONLY, myCreds: CREDS })
    renderSheet()
    await waitFor(() => expect(screen.queryByTestId('launch-refreshing')).toHaveTextContent('credentials'))
    expect(screen.getByTestId('runtime-cluster')).toHaveAttribute('aria-checked', 'true')
    await waitFor(() => expect(launchButton()).toBeEnabled())
    release('/api/me/credentials')
    await waitFor(() => expect(launchButton()).toBeEnabled())
  })

  it("does not let the first repository answer, landing late, undo a repos-folder change", async () => {
    const base = buildFetchMock(captureBody)
    let releaseFirst!: () => void
    const firstHeld = new Promise<void>(r => { releaseFirst = r })
    let reposAsked = 0
    vi.stubGlobal('fetch', vi.fn((url: string, init?: RequestInit) => {
      if (url !== '/api/repos') return base(url, init)
      reposAsked++
      const list = reposAsked === 1 ? 'old-folder-repo' : 'new-folder-repo'
      const answer = () => Promise.resolve({ ok: true, status: 200, json: () => Promise.resolve({ repos: [{ name: list, full_name: 'org/' + list, checked_out: ['workstation'] }], stale_at: null }) })
      return reposAsked === 1 ? firstHeld.then(answer) : answer()
    }))
    renderSheet()
    await screen.findByText('Repository')
    await waitFor(() => expect(screen.queryByText('Checking available engines…')).not.toBeInTheDocument())
    fireEvent.click(screen.getByTestId('repos-root-edit'))
    fireEvent.change(screen.getByTestId('repos-root-input'), { target: { value: '/elsewhere' } })
    fireEvent.click(screen.getByTestId('repos-root-save'))
    await screen.findByText('new-folder-repo')
    releaseFirst()
    await waitFor(() => expect(screen.queryByTestId('repos-skeleton')).not.toBeInTheDocument())
    expect(screen.queryByText('old-folder-repo')).not.toBeInTheDocument()
    expect(screen.getByText('new-folder-repo')).toBeInTheDocument()
  })

  it('never serves MCP tools from the cache: each open lists them live', async () => {
    const MCP = {
      mcpConnections: [{ id: 'c1', name: 'calendar', url: 'https://x/mcp', auth_kind: 'static', status: 'ok', default_tools: {} }],
      mcpTools: [{ name: 'read', description: 'reads', hash: 'h-read', annotations: { readOnlyHint: true } }],
    }
    const first = holdFetch([], MCP)
    const view = render(
      <MemoryRouter>
        <LaunchSheet open={true} onClose={vi.fn()} />
      </MemoryRouter>,
    )
    fireEvent.click(await screen.findByRole('checkbox', { name: 'calendar' }))
    await screen.findByTestId('mcp-presets-calendar')
    const toolCalls = (fn: typeof first.fn) => fn.mock.calls.filter(([u]) => u === '/api/mcp/connections/c1/tools').length
    expect(toolCalls(first.fn)).toBe(1)
    view.unmount()

    // Reopened with the connection list held: it shows from the cache at
    // once, and checking the connection asks for its tools again.
    launchClock.now = (() => { const later = Date.now() + 60_000; return () => later })()
    const second = holdFetch(['/api/mcp/connections'], MCP)
    renderSheet()
    fireEvent.click(await screen.findByRole('checkbox', { name: 'calendar' }))
    await screen.findByTestId('mcp-presets-calendar')
    expect(toolCalls(second.fn)).toBe(1)
  })
})


describe('LaunchSheet board access', () => {
  const boards = { configured: true, boards: [{ id: 'board-1', name: 'Engineering' }] }
  let capture: { value?: Record<string, unknown> }
  beforeEach(() => {
    capture = {}
    vi.stubGlobal('localStorage', makeMemoryStorage())
  })
  afterEach(() => vi.unstubAllGlobals())
  async function open(opts: Parameters<typeof buildFetchMock>[1] = {}) {
    vi.stubGlobal('fetch', buildFetchMock(capture, { sessionBoards: boards, ...opts }))
    const view = render(<MemoryRouter><LaunchSheet open onClose={vi.fn()} /></MemoryRouter>)
    await screen.findByText('Repository')
    await waitFor(() => expect(screen.queryByText('Checking available engines…')).not.toBeInTheDocument())
    return view
  }
  async function submit() {
    const button = screen.getByRole('button', { name: /Launch/ })
    await waitFor(() => expect(button).toBeEnabled())
    fireEvent.click(button)
    await waitFor(() => expect(capture.value).toBeDefined())
    return capture.value!
  }
  it.each([false, true])('offers accessible boards and submits a choice (repository: %s)', async repo => {
    await open()
    fireEvent.change(await screen.findByLabelText('Board'), { target: { value: 'board-1' } })
    if (repo) fireEvent.click(screen.getByText('myrepo'))
    expect((await submit()).board_id).toBe('board-1')
  })
  it('hides the choice when no board is configured and omits board_id', async () => {
    await open({ sessionBoards: { configured: false, boards: [] } })
    expect(screen.queryByLabelText('Board')).not.toBeInTheDocument()
    expect((await submit()).board_id).toBeUndefined()
  })
  it('starts every launch with no board, even after one was picked (#302)', async () => {
    const view = await open()
    fireEvent.change(await screen.findByLabelText('Board'), { target: { value: 'board-1' } })
    view.unmount()
    await open()
    expect(await screen.findByLabelText('Board')).toHaveValue('')
    expect((await submit()).board_id).toBeUndefined()
  })
  it('keeps a selected board when the target cannot carry it and requires an explicit clear', async () => {
    await open()
    fireEvent.change(await screen.findByLabelText('Board'), { target: { value: 'board-1' } })
    fireEvent.click(screen.getByTestId('runtime-daemon'))
    fireEvent.click(screen.getByTestId('agent-ack'))
    expect(screen.getByRole('button', { name: /Launch/ })).toBeDisabled()
    expect(screen.getByTestId('launch-blocked-reason')).toHaveTextContent('Clear the board')
    fireEvent.change(screen.getByLabelText('Board'), { target: { value: '' } })
    expect((await submit()).board_id).toBeUndefined()
  })
  it('offers a board on This machine when its daemon dials the gateway through the server', async () => {
    await open({ daemon: { mcp_gateway_via_server: true } })
    fireEvent.change(await screen.findByLabelText('Board'), { target: { value: 'board-1' } })
    fireEvent.click(screen.getByTestId('runtime-daemon'))
    fireEvent.click(screen.getByTestId('agent-ack'))
    const body = await submit()
    expect(body.runtime).toBe('daemon')
    expect(body.board_id).toBe('board-1')
  })
  it('supports a Codex board session only when its sandbox advertises grants', async () => {
    await open({ daemon: { codex_restricted: true } })
    fireEvent.change(await screen.findByLabelText('Board'), { target: { value: 'board-1' } })
    fireEvent.click(await screen.findByTestId('engine-codex'))
    const body = await submit()
    expect(body.engine).toBe('codex')
    expect(body.board_id).toBe('board-1')
  })
  it.each(['engine-codex'])('blocks a preserved board for an unsupported choice: %s', async choice => {
    await open()
    fireEvent.change(await screen.findByLabelText('Board'), { target: { value: 'board-1' } })
    fireEvent.click(await screen.findByTestId(choice))
    expect(screen.getByRole('button', { name: /Launch/ })).toBeDisabled()
    expect(screen.getByLabelText('Board')).toHaveValue('board-1')
  })
  it('offers retry after failure and allows launching without a board', async () => {
    await open({ sessionBoards: 'fail' })
    expect(await screen.findByRole('button', { name: 'Retry boards' })).toBeInTheDocument()
    expect((await submit()).board_id).toBeUndefined()
  })
  // #302: a board picked for one launch gave the next, unrelated session Full access to it.
  it('never pre-selects a board, and forgets one an older version remembered', async () => {
    localStorage.setItem('blerg.launch.board', 'board-1')
    await open()
    expect(await screen.findByLabelText('Board')).toHaveValue('')
    expect(localStorage.getItem('blerg.launch.board')).toBeNull()
    expect((await submit()).board_id).toBeUndefined()
  })
  it('does not remember a board picked for one launch', async () => {
    await open()
    fireEvent.change(await screen.findByLabelText('Board'), { target: { value: 'board-1' } })
    expect(localStorage.getItem('blerg.launch.board')).toBeNull()
  })
})
