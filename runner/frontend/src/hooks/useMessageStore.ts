import { create } from 'zustand'
import type { MessageInfo, InitialState, MessageCreated, MessageAnswered } from '../types'
import { onMessage } from '../ws'
import { useToastStore } from './useToastStore'
import { useSessionStore } from './useSessionStore'
import { sessionLabel } from '../notify'
import { sessionRole } from '../lib/sessionRole'

interface MessageStore {
  messages: MessageInfo[]
}

export const useMessageStore = create<MessageStore>(() => {
  // Register WS handlers once at store creation time
  onMessage<InitialState>('initial_state', (msg) => {
    useMessageStore.setState({ messages: msg.messages ?? [] })
  })

  onMessage<MessageCreated>('message_created', (msg) => {
    const previous = useMessageStore.getState().messages.find(m => m.id === msg.message.id)
    // A repeated creation also carries escalation. Preserve settled state if an old delivery arrives.
    if (previous && previous.status !== 'open' && msg.message.status === 'open') return
    if (previous?.answerable === true && msg.quiet && msg.message.answerable !== true) return
    useMessageStore.setState(state => ({ messages: previous
      ? state.messages.map(m => m.id === msg.message.id ? msg.message : m)
      : [msg.message, ...state.messages] }))
    if (previous && !(previous.answerable !== true && msg.message.answerable === true)) return

    // Fire a toast for the newly received live message — unless the server marks it quiet (an ask
    // from a session nobody attends).
    if (msg.quiet) return
    const session = useSessionStore.getState().sessions.find(s => s.id === msg.message.session_id)
    if (session && sessionRole(session) === 'worker') return
    const label = session ? sessionLabel(session) : msg.message.session_id
    useToastStore.getState().addToast({
      title: `${label} · ${msg.message.kind}`,
      // Only the first paragraph: a long question (a plan change) lives in Needs you and its dialog.
      body: toastBody(msg.message.body),
      url: `/sessions/${msg.message.session_id}`,
      variant: 'message',
    })
  })

  onMessage<MessageAnswered>('message_answered', (msg) => {
    useMessageStore.setState((state) => ({
      messages: state.messages.map(m => m.id === msg.message.id ? msg.message : m),
    }))
  })

  return { messages: [] }
})

// ─── Selectors ────────────────────────────────────────────────────────────────

/** Count of messages where status === 'open' (needs the user's attention). */
export function selectOpenCount(state: MessageStore): number {
  return state.messages.filter(m => m.status === 'open').length
}

/**
 * Returns a selector function that filters messages to a single session.
 *
 * WARNING: for one-shot `getState()` reads only. Do NOT pass directly to a
 * Zustand `useStore` hook — it creates a new array each call → infinite re-render.
 */
export function selectBySession(sessionId: string): (state: MessageStore) => MessageInfo[] {
  return (state) => state.messages.filter(m => m.session_id === sessionId)
}

/** A toast names the message, it doesn't carry it: the first paragraph, at most 240 characters. */
export function toastBody(body: string): string {
  const first = body.split(/\n\s*\n/)[0].replace(/\s+/g, ' ').trim()
  return first.length > 240 ? first.slice(0, 239).trimEnd() + '…' : first
}
