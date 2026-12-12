<script lang="ts">
  import { onMount } from 'svelte'
  import { encodeKey, encodePaste } from './keys'
  import { cellAt, contentBounds, gridSize, measure, paint, type Metrics } from './paint'
  import { applyFrame, blank, type Screen } from './screen'
  import { altPages, mouseWheel, wheelRows } from './scroll'
  import { contains, selectedText, type Selection } from './selection'
  import { monoStack, theme } from '../theme'
  import { request } from '../workspace'

  interface NativeEvent {
    type: string
    owner_id?: string
    reason?: string
    title?: string
    scrolled?: number
    exit_code?: number
    is_owner?: boolean
  }

  let { sessionId, title, agent = '', history = false, onclose }: { sessionId: string; title: string; agent?: string; history?: boolean; onclose: () => void } = $props()

  let box: HTMLDivElement
  let canvas: HTMLCanvasElement
  let input: HTMLTextAreaElement
  let screen = $state<Screen>(blank())
  let output = $state('') // a pipe session sends raw output, no screen
  let status = $state('connecting…')
  let mode = $state<'native' | 'canvas'>('canvas')
  let nativeTitle = $state('')
  let header: HTMLElement
  let nativeOwner = $state(false)
  let metrics: Metrics | undefined
  let selection = $state<Selection | undefined>()
  let composing = false
  let sent = { cols: 0, rows: 0 }
  let api: Window["go"]["main"]["App"]
  let terminalId = ''
  let owner = false
  let hasScreen = false

  function boxBounds() {
    return contentBounds(box.getBoundingClientRect(), $theme.padding + 4)
  }

  function nativeBounds() {
    const r = box.getBoundingClientRect()
    return { x: r.left, y: r.top, width: Math.max(10, r.width), height: Math.max(10, r.height) }
  }

  function redraw() {
    if (mode === 'native' || !metrics || !canvas) return
    const dpr = window.devicePixelRatio || 1
    const cw = Math.round(screen.cols * metrics.w * dpr), ch = Math.round(screen.rows * metrics.h * dpr)
    if (canvas.width !== cw || canvas.height !== ch) {
      canvas.width = cw
      canvas.height = ch
    }
    canvas.style.width = `${screen.cols * metrics.w}px`
    canvas.style.height = `${screen.rows * metrics.h}px`
    const ctx = canvas.getContext('2d')!
    ctx.setTransform(dpr, 0, 0, dpr, 0, 0)
    paint(ctx, screen, metrics, document.activeElement === input, (x, y) => contains(selection, x, y),
      { cursor: $theme.cursor, selection: $theme.selection_background, selectionInk: $theme.selection_foreground })
  }
  $effect(() => {
    mode
    screen
    selection
    $theme.background_opacity
    $theme.cursor
    $theme.selection_background
    $theme.selection_foreground
    schedule()
  })
  // frames come faster than the screen refreshes: paint once per animation frame
  let pending = false
  function schedule() {
    if (pending || mode === 'native') return
    pending = true
    requestAnimationFrame(() => {
      pending = false
      redraw()
    })
  }

  let fitFrame = 0
  let fitting = false
  let fitAgain = false
  let disposed = false

  function scheduleFit() {
    if (disposed || fitFrame) return
    fitFrame = requestAnimationFrame(() => {
      fitFrame = 0
      void fitSize()
    })
  }

  async function fitSize() {
    if (fitting) {
      fitAgain = true
      return
    }
    fitting = true
    try {
      await applySize()
    } finally {
      fitting = false
      if (fitAgain) {
        fitAgain = false
        scheduleFit()
      }
    }
  }

  async function applySize() {
    if (mode === 'native') {
      const b = nativeBounds()
      await api.SetNativeTerminalBounds?.(terminalId, b.x, b.y, b.width, b.height).catch(() => {})
      const next = header?.querySelector('em, button')
      const anchor = next?.getBoundingClientRect()
      const color = header?.querySelector('.native-label-color')
      const channels = color ? getComputedStyle(color).color.match(/[\d.]+/g) : null
      if (anchor && channels && channels.length >= 3) {
        const [red, green, blue] = channels.map(value => Number(value) / 255)
        await api.LayoutNativeScrollLabel?.(terminalId, anchor.left - 12, anchor.top + anchor.height / 2, red, green, blue).catch(() => {})
      }
      return
    }
    if (!metrics) return
    const b = boxBounds()
    const { cols, rows } = gridSize(metrics, b.width, b.height)
    if (owner && terminalId && (cols !== sent.cols || rows !== sent.rows)) {
      try {
        await api.ResizeTerminal(terminalId, cols, rows)
        sent = { cols, rows }
      } catch (e) {
        status = String(e)
      }
    }
  }

  onMount(() => {
    metrics = measure(canvas.getContext('2d')!, monoStack($theme), $theme.font_size)
    api = window.go.main.App
    let stopped = false
    let unsubscribe: (() => void) | undefined

    if (history) {
      status = 'Loading saved output…'
      void request<{frame?: string; screen?: string}>('preview', sessionId).then(result => {
        if (stopped) return
        if (result.screen) {
          const bytes = Uint8Array.from(atob(result.screen), c => c.charCodeAt(0))
          output = new TextDecoder().decode(bytes).replace(/\x1b\[[0-?]*[ -/]*[@-~]/g, '')
        } else if (result.frame) {
          const bytes = Uint8Array.from(atob(result.frame), c => c.charCodeAt(0))
          screen = applyFrame(blank(), JSON.parse(new TextDecoder().decode(bytes)))
        }
        status = 'Saved output · read only'
      }).catch((e: unknown) => { if (!stopped) status = String(e) })
      return () => { stopped = true; unsubscribe?.() }
    }

    async function connectNative(): Promise<boolean> {
      if (typeof api.OpenNativeTerminal !== 'function') return false
      try {
        const b = nativeBounds()
        const id = await api.OpenNativeTerminal(sessionId, b.x, b.y, b.width, b.height, $theme.font_size)
        if (stopped) {
          await api.Detach(id).catch(() => {})
          return true
        }
        terminalId = id
        mode = 'native'
        scheduleFit()
        unsubscribe = window.runtime.EventsOn(`flows:terminal-native:${terminalId}`, (evt: NativeEvent) => {
          if (stopped) return
          switch (evt.type) {
            case 'ready':
              if (status === 'connecting…') status = ''
              scheduleFit()
              break
            case 'input_owner':
              nativeOwner = owner = !!evt.is_owner
              status = owner ? '' : `Viewing · input owned by another terminal · ${agent}`
              scheduleFit()
              break
            case 'title':
              if (evt.title) nativeTitle = evt.title
              break
            case 'fenced':
              status = `Input fenced: ${evt.reason || 'not input owner'}`
              break
            case 'display_changed':
              scheduleFit()
              break
            case 'close_requested':
            case 'exit':
              onclose()
              break
          }
        })
        return true
      } catch {
        return false
      }
    }

    async function connectCanvas() {
      mode = 'canvas'
      try {
        terminalId = await api.AttachScreen(sessionId)
        if (stopped) {
          await api.Detach(terminalId)
          return
        }
        unsubscribe = window.runtime.EventsOn(`flows:terminal:${terminalId}`, (frame: { kind: number; data: string }) => {
          if (frame.kind === 7) {
            hasScreen = true
            output = ''
            screen = applyFrame(screen, JSON.parse(frame.data))
            if (status === 'connecting…') status = ''
          } else if (frame.kind === 1 && !hasScreen) {
            output = (output + frame.data).slice(-200_000)
            if (status === 'connecting…') status = ''
          } else if (frame.kind === 5) {
            owner = JSON.parse(frame.data).owner_id === terminalId
            status = owner ? '' : `Viewing · input owned by another terminal · ${agent}`
            if (owner) scheduleFit()
          } else if (frame.kind === 6) {
            onclose()
          }
        })
        await api.StreamTerminal(terminalId)
      } catch (e) {
        if (!stopped) status = String(e)
      } finally {
        owner = false
      }
    }

    async function connect() {
      if (await connectNative()) return
      if (!stopped) await connectCanvas()
    }

    void connect()
    const ro = new ResizeObserver(scheduleFit)
    ro.observe(box)
    window.addEventListener('resize', scheduleFit)
    let dprQuery: MediaQueryList | undefined
    function onDprChange() {
      if (stopped) return
      watchDpr()
      scheduleFit()
      schedule()
    }
    function watchDpr() {
      dprQuery?.removeEventListener('change', onDprChange)
      if (typeof window.matchMedia !== 'function') return
      dprQuery = window.matchMedia(`(resolution: ${window.devicePixelRatio || 1}dppx)`)
      dprQuery.addEventListener('change', onDprChange)
    }
    watchDpr()
    input.focus()
    return () => {
      stopped = true
      unsubscribe?.()
      disposed = true
      cancelAnimationFrame(fitFrame)
      ro.disconnect()
      window.removeEventListener('resize', scheduleFit)
      dprQuery?.removeEventListener('change', onDprChange)
      if (terminalId) api.Detach(terminalId).catch(() => {})
    }
  })

  function send(data: string) {
    selection = undefined
    if (owner && terminalId) api.WriteTerminal(terminalId, data).catch((e: unknown) => (status = String(e)))
  }

  let wheelRest = 0
  let pageRest = 0
  function wheel(e: WheelEvent) {
    if (mode === 'native' || !metrics || output) return
    const r = wheelRows(wheelRest, e, metrics.h, screen.rows)
    wheelRest = r.rest
    if (r.rows === 0) return
    // claude on its full screen always reads the mouse (SGR); an older host does not say so
    const mouse = screen.mouse || (screen.alt && agent === 'claude')
    if (mouse) {
      // the program scrolls itself (claude's transcript): it gets the wheel where the pointer is
      const c = canvas.getBoundingClientRect()
      const at = cellAt(metrics, e.clientX - c.left, e.clientY - c.top)
      const x = Math.max(0, Math.min(screen.cols - 1, at.x)), y = Math.max(0, Math.min(screen.rows - 1, at.y))
      if (owner) api.WriteTerminal(terminalId, mouseWheel(r.rows, x, y, screen.mousesgr || !screen.mouse)).catch(() => {})
    } else if (screen.alt) {
      const p = altPages(pageRest, r.rows, screen.rows)
      pageRest = p.rest
      if (p.keys) send(p.keys)
    } else scroll(r.rows)
  }
  function scroll(rows: number) {
    selection = undefined // it was drawn on the rows that move away
    if (terminalId) api.ScrollScreen(terminalId, rows).catch((e: unknown) => (status = String(e)))
  }

  function keydown(e: KeyboardEvent) {
    if (history) {
      if (e.metaKey && e.key === 'w') { e.preventDefault(); onclose() }
      else e.preventDefault()
      return
    }
    if (mode === 'native') {
      if (e.metaKey && e.key === 'w') {
        e.preventDefault()
        onclose()
      }
      return
    }
    if (composing || e.isComposing) return
    if (e.metaKey && e.key === 'w') { // Esc belongs to the program (claude cancels with it)
      e.preventDefault()
      onclose()
      return
    }
    if (e.shiftKey && (e.key === 'PageUp' || e.key === 'PageDown') && !screen.alt) {
      e.preventDefault()
      scroll((e.key === 'PageUp' ? -1 : 1) * Math.max(1, screen.rows - 1))
      return
    }
    if (e.metaKey && e.key === 'c' && selection) {
      e.preventDefault()
      copy(selectedText(screen, selection))
      return
    }
    const data = encodeKey(e, screen.appkey)
    if (data !== undefined) {
      e.preventDefault()
      send(data)
    }
  }
  // copy goes through the app: WKWebView refuses navigator.clipboard outside a secure origin
  function copy(text: string) {
    api.Clipboard(text).then(
      (ok: boolean) => { if (!ok) status = 'could not copy' },
      (e: unknown) => (status = `could not copy: ${e}`),
    )
  }
  function paste(e: ClipboardEvent) {
    if (mode === 'native') return
    e.preventDefault()
    const t = e.clipboardData?.getData('text/plain')
    if (t) send(encodePaste(t, screen.paste))
  }
  function compositionend(e: CompositionEvent) {
    if (mode === 'native') return
    composing = false
    if (e.data) send(e.data)
    input.value = ''
  }

  function focusTerminal() {
    if (mode === 'native') {
      if (terminalId) api.FocusNativeTerminal?.(terminalId).catch(() => {})
    } else {
      input.focus()
    }
  }

  function claimInput() {
    if (mode === 'native' && terminalId) {
      api.ClaimNativeTerminalInput?.(terminalId)
        .then(() => api.FocusNativeTerminal?.(terminalId))
        .catch((e: unknown) => (status = String(e)))
    }
  }

  let dragging = false
  function cell(e: PointerEvent) {
    const r = canvas.getBoundingClientRect()
    return cellAt(metrics!, e.clientX - r.left, e.clientY - r.top)
  }
  function down(e: PointerEvent) {
    if (mode === 'native' || !metrics) return
    dragging = true
    const p = cell(e)
    selection = { from: p, to: p }
    canvas.setPointerCapture(e.pointerId)
  }
  function move(e: PointerEvent) {
    if (mode !== 'native' && dragging && selection) selection = { from: selection.from, to: cell(e) }
  }
  function up() {
    if (mode === 'native') return
    dragging = false
    if (selection && selection.from.x === selection.to.x && selection.from.y === selection.to.y) selection = undefined
    input.focus()
  }

  let displayTitle = $derived(mode === 'native' ? (nativeTitle || title) : (screen.title || title))
</script>

<div class="overlay" role="dialog" aria-label={title} data-renderer={mode}>
  <div class="window" class:native={mode === 'native'}>
    <header bind:this={header}>
      <span>{displayTitle}</span>
      {#if mode === 'canvas' && screen.scrolled > 0}<em>↑ {screen.scrolled} lines back · type to return</em>{/if}
      <i class="native-label-color" aria-hidden="true"></i>
      {#if status}<em>{status}</em>{/if}
      {#if mode === 'native' && !nativeOwner && status}
        <button class="quiet" onclick={claimInput}>Claim input</button>
      {/if}
      <button class="quiet" onclick={onclose} title="Close (the session keeps running)">⌘W ✕</button>
    </header>
    <div class="box" style:--pad="{$theme.padding}px" bind:this={box} onclick={focusTerminal} onwheel={wheel} role="presentation">
      {#if mode === 'canvas' && output}<pre>{output}</pre>{/if}
      <canvas bind:this={canvas} onpointerdown={down} onpointermove={move} onpointerup={up} class:hidden={mode === 'native' || !!output}></canvas>
      <textarea
        bind:this={input}
        class="input"
        aria-label="terminal input"
        onkeydown={keydown}
        onpaste={paste}
        oncompositionstart={() => (composing = true)}
        oncompositionend={compositionend}
        onblur={() => schedule()}
        onfocus={() => schedule()}
      ></textarea>
    </div>
  </div>
</div>

<style>
  .overlay { position: fixed; inset: 0; background: color-mix(in srgb, var(--bg-solid) 55%, transparent); backdrop-filter: blur(6px);
    display: flex; align-items: center; justify-content: center; z-index: 10; }
  .window { width: 88vw; height: 84vh; background: var(--bg); border: 1px solid var(--border); border-radius: var(--radius);
    display: flex; flex-direction: column; overflow: hidden; }
  .window.native { background: transparent; }
  .window.native header { background: var(--bg); }
  .window.native .box { padding: 0; }
  header { display: flex; gap: 12px; align-items: center; height: 36px; padding: 0 6px 0 14px; border-bottom: 1px solid var(--border-subtle); }
  header span { flex: 1; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; font: 600 11px var(--mono);
    letter-spacing: 0.08em; text-transform: uppercase; color: var(--text-2); }
  .native-label-color { position: absolute; color: var(--text-3); }
  header em { font: 11px var(--mono); font-style: normal; color: var(--text-3); }
  .box { flex: 1; min-height: 0; padding: calc(var(--pad, 5px) + 4px); position: relative; overflow: hidden; }
  canvas { display: block; cursor: text; }
  .hidden { display: none; }
  pre { height: 100%; overflow: auto; font: var(--term-size, 13px)/1.3 var(--mono); white-space: pre-wrap; color: var(--text); }
  .input { position: absolute; opacity: 0; width: 1px; height: 1px; left: 0; top: 0; resize: none; }
</style>
