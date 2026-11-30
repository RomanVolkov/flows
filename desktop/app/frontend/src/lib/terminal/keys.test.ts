import { describe, expect, it } from 'vitest'
import { encodeKey } from './keys'

describe('terminal arrow keys', () => {
  it('encodes arrows as standard cursor sequences', () => {
    expect(encodeKey({ key: 'ArrowUp' })).toBe('\x1b[A')
    expect(encodeKey({ key: 'ArrowDown' })).toBe('\x1b[B')
    expect(encodeKey({ key: 'ArrowLeft' })).toBe('\x1b[D')
    expect(encodeKey({ key: 'ArrowRight' })).toBe('\x1b[C')
  })

  it('uses application cursor sequences when the program requests them', () => {
    expect(encodeKey({ key: 'ArrowUp' }, true)).toBe('\x1bOA')
    expect(encodeKey({ key: 'ArrowRight' }, true)).toBe('\x1bOC')
  })
})
