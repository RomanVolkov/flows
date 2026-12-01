import { writable } from 'svelte/store'
import { request } from './workspace'

export interface RenameState {
  busy: boolean
  error?: string
}

export const renameStates = writable<Record<string, RenameState>>({})

export async function autoRenameNode(id: string) {
  renameStates.update(states => ({ ...states, [id]: { busy: true } }))
  try {
    await request('autoRenameNode', id)
    window.go.main.App.Follow()
  } catch (error) {
    renameStates.update(states => ({ ...states, [id]: { busy: false, error: String(error) } }))
    return
  }
  renameStates.update(states => ({ ...states, [id]: { busy: false } }))
}
