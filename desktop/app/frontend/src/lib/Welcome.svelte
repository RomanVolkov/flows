<script lang="ts">
  import { onMount } from 'svelte'
  import session from '../assets/welcome/session.png'
  import authoring from '../assets/welcome/authoring.png'
  import schedule from '../assets/welcome/schedule.png'
  import palette from '../assets/welcome/palette.png'

  let { onclose, onstart }: { onclose: () => void; onstart: () => void } = $props()
  const slides = [
    { title: 'Start a session', text: 'Press ⌘N, pick a coding agent, and choose a project folder. Leave the folder empty to start a plain chat.', image: session, alt: 'New session form with the coding harness scenario and repository field' },
    { title: 'Make your own workflow', text: 'In New session, choose “Create or improve a tool or workflow” and describe a task you repeat. Already have a workflow? Import it in Settings → General.', image: authoring, alt: 'Workflow selected in the package creation form' },
    { title: 'Schedule recurring work', text: 'In Settings, use Scheduled workflows to choose when a workflow runs. Under Environment, save variables for future runs in your macOS Keychain.', image: schedule, alt: 'Cron and time zone fields in Scheduled workflows' },
    { title: 'Jump anywhere with ⌘K', text: 'From the workspace, press ⌘K to search commands and workflows. Choose “Find an agent…” to jump to a running agent on the canvas and open its terminal.', image: palette, alt: 'Command palette showing New session, Settings, Find an agent, and a workflow' },
  ]
  let index = $state(0)
  let dialog: HTMLDialogElement
  onMount(() => { dialog.showModal() })

  function navigate(event: KeyboardEvent) {
    if (event.metaKey && event.key.toLowerCase() === 'w') {
      event.preventDefault()
      event.stopImmediatePropagation()
      onclose()
      return
    }
    if (event.metaKey && event.key.toLowerCase() === 'n') {
      event.preventDefault()
      onstart()
    } else if (event.key === 'ArrowLeft' || event.key === 'ArrowRight') {
      event.preventDefault()
      index = Math.max(0, Math.min(slides.length - 1, index + (event.key === 'ArrowRight' ? 1 : -1)))
    }
  }
</script>

<dialog bind:this={dialog} aria-label="Welcome to Flows" oncancel={onclose} onkeydown={navigate}>
  <header><span>Welcome to Flows</span><button class="quiet" aria-label="Close welcome guide" onclick={onclose}>×</button></header>
  <div class="preview"><img src={slides[index].image} alt={slides[index].alt}/></div>
  <section aria-live="polite" aria-atomic="true">
    <h2>{slides[index].title}</h2><p>{slides[index].text}</p>
  </section>
  <footer>
    <button aria-label="Previous slide" disabled={index === 0} onclick={() => index--}>←</button>
    <span>{index + 1} / {slides.length}</span>
    <button aria-label="Next slide" disabled={index === slides.length - 1} onclick={() => index++}>→</button>
    <button class="primary" onclick={onstart}>Start a session</button>
  </footer>
</dialog>

<style>
  dialog { box-sizing: border-box; width: min(660px, calc(100vw - 32px)); max-height: calc(100vh - 32px); margin: auto; padding: 0; overflow: auto; color: var(--text); background: var(--elevated); border: 1px solid var(--border); border-radius: var(--radius); box-shadow: 0 24px 80px #0006; }
  dialog::backdrop { background: color-mix(in srgb, var(--bg-solid) 60%, transparent); backdrop-filter: blur(4px); }
  header, footer { display: flex; align-items: center; gap: 12px; padding: 14px 22px; }
  header { justify-content: space-between; font: 600 13px var(--mono); }
  header button { font-size: 20px; }
  .preview { display: flex; align-items: center; justify-content: center; height: clamp(110px, 24vh, 185px); padding: 10px 24px; background-color: var(--bg-solid); background-image: radial-gradient(var(--border) 1px, transparent 1px); background-size: 12px 12px; }
  img { display: block; width: min(100%, 520px); height: 100%; object-fit: contain; }
  section { padding: 20px 24px 8px; min-height: 105px; }
  h2 { margin: 0 0 8px; font-size: clamp(21px, 4vw, 29px); }
  p { margin: 0; line-height: 1.5; color: var(--text-2); }
  footer { border-top: 1px solid var(--border-subtle); }
  footer span { font: 12px var(--mono); color: var(--text-2); }
  .primary { margin-left: auto; }
</style>
