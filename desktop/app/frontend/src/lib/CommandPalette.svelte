<script lang="ts">
  import { onMount } from 'svelte'
  import { actions, keyOf, mainEntries, search, type Entry } from './palette'
  import { request, type WorkflowSummary } from './workspace'

  let { harnesses, onchoose, onclose }: {
    harnesses: Entry[]
    onchoose: (entry: Entry) => void
    onclose: () => void
  } = $props()

  let dialog: HTMLDialogElement
  let input: HTMLInputElement
  let nested = $state(false), query = $state(''), mainQuery = ''
  let highlighted = $state('')
  let workflows = $state<WorkflowSummary[]>([])
  let libraryStatus = $state('Loading workflows…')
  let rows = $derived(nested && !harnesses.length ? [actions[0]]
    : search(nested ? harnesses : mainEntries(workflows), query))
  let active = $derived(rows.find(row => keyOf(row) === highlighted) ?? rows[0])
  let index = $derived(rows.indexOf(active))

  onMount(() => {
    dialog.showModal()
    input.focus()
    let closed = false
    let timer: ReturnType<typeof setTimeout>
    async function refresh() {
      try {
        const result = await request<{ workflows: WorkflowSummary[]; preparing: boolean }>('workflows')
        if (closed) return
        workflows = result.workflows ?? []
        libraryStatus = result.preparing ? 'Preparing workflows…' : ''
        if (result.preparing) timer = setTimeout(refresh, 400)
      } catch {
        if (!closed) libraryStatus = 'Workflows could not be loaded.'
      }
    }
    void refresh()
    return () => { closed = true; clearTimeout(timer) }
  })

  $effect(() => {
    if (index >= 0) dialog?.querySelector('#palette-option-' + index)?.scrollIntoView({block:'nearest'})
  })

  function choose(entry: Entry) {
    if (entry.kind === 'find') {
      mainQuery = query
      nested = true
      query = ''
      highlighted = ''
      input.focus()
    } else onchoose(entry)
  }

  function back() {
    nested = false
    query = mainQuery
    highlighted = 'find'
    input.focus()
  }

  function keyboard(event: KeyboardEvent) {
    if (event.isComposing) return
    if (event.key === 'ArrowDown' || event.key === 'ArrowUp') {
      event.preventDefault()
      if (rows.length) highlighted = keyOf(rows[(index + (event.key === 'ArrowDown' ? 1 : -1) + rows.length) % rows.length])
    } else if (event.key === 'Enter' && active) {
      event.preventDefault()
      if (!event.repeat) choose(active)
    }
  }
</script>

<dialog bind:this={dialog} aria-label="Command palette" oncancel={e=>{e.preventDefault(); if(nested) back(); else onclose()}}>
  <div class="search">
    {#if nested}<button class="quiet" aria-label="Back to commands" onclick={back}>←</button>{:else}<span aria-hidden="true">⌘</span>{/if}
    <input bind:this={input} role="combobox" aria-label={nested ? 'Find an agent' : 'Search commands and workflows'}
      aria-controls="palette-results" aria-expanded="true" aria-autocomplete="list"
      aria-activedescendant={active ? 'palette-option-' + index : undefined}
      placeholder={nested ? 'Find a running agent…' : 'Search commands and workflows…'}
      bind:value={query} oninput={()=>highlighted=''} onkeydown={keyboard} autocomplete="off" spellcheck="false"/>
  </div>
  {#if nested && !harnesses.length}<p role="status">No agents running.</p>{/if}
  <div role="listbox" aria-label={nested ? 'Agent results' : 'Command results'} id="palette-results">
    {#each rows as row, i (keyOf(row))}
      <button role="option" aria-selected={row===active} id={'palette-option-'+i} tabindex="-1"
        onmousedown={e=>e.preventDefault()} onclick={()=>choose(row)}>
        <strong>{row.title}</strong>
        <span class="meta">
          <small>{row.detail}</small>
          {#if row.kind === 'harness'}
            <span class="status-icon {row.status}"
              aria-label={row.status === 'working' ? 'Working' : row.status === 'unread' ? 'Waiting for input (unread)' : 'Waiting for input'}
              title={row.status === 'working' ? 'Working' : row.status === 'unread' ? 'Waiting for input (unread)' : 'Waiting for input'}></span>
          {/if}
        </span>
      </button>
    {/each}
  </div>
  {#if !rows.length}<p role="status">No matches.</p>{/if}
  {#if !nested && libraryStatus}<p role="status">{libraryStatus}</p>{/if}
  <footer><span>↑ ↓ Navigate</span><span>↵ Open</span><span>esc {nested ? 'Back' : 'Close'}</span></footer>
</dialog>

<style>
  dialog { width:min(580px,calc(100vw - 32px)); max-height:80vh; box-sizing:border-box; margin:clamp(16px,14vh,130px) auto auto; padding:0; color:var(--text); background:var(--elevated); border:1px solid var(--border); border-radius:var(--radius); box-shadow:0 20px 70px #0007; }
  dialog::backdrop { background:color-mix(in srgb,var(--bg-solid) 52%,transparent); backdrop-filter:blur(4px); }
  .search { display:flex; align-items:center; gap:12px; padding:12px 16px; border-bottom:1px solid var(--border); }
  .search span { color:var(--accent); font:20px var(--mono); }
  .search input { flex:1; min-width:0; border:0; background:transparent; color:var(--text); font-size:14pt; outline:none; }
  [role=listbox] { max-height:48vh; overflow:auto; padding:6px; }
  [role=option] { font-size:11pt; width:100%; min-height:38px; height:auto; padding:7px 10px; display:flex; align-items:center; justify-content:space-between; gap:14px; background:transparent; border:1px solid transparent; text-align:left; }
  [role=option][aria-selected=true] { border-color:var(--border); background:var(--surface); color:var(--accent); }
  strong, small { overflow:hidden; text-overflow:ellipsis; white-space:nowrap; }
  small { font:10.25pt var(--mono); color:var(--text-2); }
  .meta { display:inline-flex; align-items:center; gap:8px; min-width:0; flex-shrink:0; }
  .status-icon { display:inline-block; flex:0 0 auto; box-sizing:border-box; border-radius:50%; }
  .status-icon.working { width:12px; height:12px; border:2px solid color-mix(in srgb,var(--state-running) 25%,transparent); border-top-color:var(--state-running); animation:palette-spin 0.85s linear infinite; }
  .status-icon.unread { width:9px; height:9px; background:var(--attention,var(--accent)); box-shadow:0 0 0 2px color-mix(in srgb,var(--attention,var(--accent)) 25%,transparent); }
  .status-icon.waiting { width:9px; height:9px; border:1.5px solid var(--state-running); background:color-mix(in srgb,var(--state-running) 22%,transparent); }
  @keyframes palette-spin { to { transform:rotate(360deg); } }
  p, footer { padding:8px 16px; margin:0; color:var(--text-2); font:11pt var(--mono); }
  footer { display:flex; gap:16px; border-top:1px solid var(--border-subtle); }
</style>
