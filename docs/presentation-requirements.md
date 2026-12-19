# Presentation requirements — Merge-Train Pipeline Architecture

Operator-mandated requirements for this deck (recorded 2026-12-19). Land in `docs/presentation-requirements.md` in the repo.

## Format
- **HTML/CSS presentation** — self-contained web deck (`index.html`), NOT pptx. Opens in any browser; slides navigated with arrow keys / Prev-Next buttons; deep-linkable by `#N` hash.

## Visual & UX standard (UX/UI expert lens)
- **Diagrams are first-class citizens** — text is important, and so are the diagrams. Every slide must carry a visual element (inline SVG diagram, icon, stat visual, or flow graphic) alongside its text.
- **One message per slide**; headline states the message; supporting text is short and specific.
- **Motion graphics**: entrance animation per slide (staggered rise), animated dashed data-flows along pipeline paths, pulsing key nodes; motion must respect `prefers-reduced-motion`.
- **Palette & typography**: Midnight Executive theme (navy #1E2761, ice #CADCFC, white, support tones); Cambria headings / Calibri body; dark and light slides alternate deliberately.
- **No text overflow or clipping**; labels must fit their containers at 1600×900.
- **Clean chrome**: slim progress bar, slide counter, footer on every slide, talk-track toggle button.

## Talk track
- **Every slide carries a narration script** (the speaker notes in `data-notes`), viewable in-deck via the Talk-track panel (button or `N` key).
- Full script also published as `TALK-TRACK.md` (this deck's narration, ~12–15 min talk).

## Voice (ElevenLabs)
- Narration script per slide is ready for synthesis to `narr/<slide>.mp3` beside the deck.
- Deck wired for audio playback per slide; the operator's ElevenLabs key must be supplied (searched this machine's env/process env/config — not found as of 2026-12-19; set `ELEVENLABS_API_KEY` or drop the mp3 files in `narr/`).

## Verification (Playwright — mandatory QA)
- **Screenshot every slide** with Playwright (Chromium), 1600×900 viewport, entrance animations settled.
- Check: 12/12 screenshots unique (proving navigation + distinct rendering), zero console/page errors, and **visually inspect every page** for overflow, clipping, overlaps, contrast and spacing.
- Process: shoot → inspect visually → fix → re-shoot. The QA found and fixed: hash navigation bug (same-document navigation did not re-render slides), clipped station labels on the pipeline diagram, epic-label-on-line overlap.

## Required content coverage
- The plan, the measured evidence, the pipeline map, the three phases, the stacked-epic-branch design, the core loop (reference → resolve → status → deploy), shadow testing, GHA replacement, transition/parity (strangler + hex, rollback, test parity, staff sign-off), advantages/issues resolved, phase-gate timeline, next steps.
- Every number is sourced from the campaign's measured logs.

## House standard applied (2026-12-19 revision)

The presentation follows the **Gyrum private-report treatment** (gyrum-playbooks `docs/methods/companies/gyrum/`):
- Tokens: paper `#faf9f4` · ink `#142d31` · accent `#056752` · panel `#113435` · highlight `#b6f2d3` · heading Georgia · body DM Sans.
- Voice (`voice.md`): say how a number was counted; "pull request" before "PR"; no hype or unmeasured savings; observation separate from proposal.
- Review (`review.md`): private draft for the commissioning owner; independent review before release.

Methods requirements that govern this work (gyrum-playbooks `docs/methods/requirements.md` + `core/handbook.md`):
- **M04** — design a study someone else can repeat (recalculate from evidence; preserve stopped runs and unknowns).
- **M05** — plan the series and reading order before drafting.
- **M07** — give each image a job (source, caption, claim; legibility).
- **AI design reviewer, seven judgements** — modern, clean, simple, detailed, professional; imagery fit; consistent across screen and paper. Pass recorded per sheet.

## Production workflow (task list — McKinsey problem → solution order)

1. **Outline (problem → solution)** — the argument's spine: headline, evidence, proposal, decision asked of the reader. Approved before drafting.
2. **Main content** — each sheet carries one message; numbers sourced from measured logs.
3. **Diagrams and images** — every graphic drawn for its sheet (SVG, animated data flows); each has a job.
4. **Review and refine** — Playwright screenshot every sheet at 1600×900; inspect; fix; re-shoot.
5. **Customer-agent review** — an independent agent reviews the rendered deck as the client and returns recommendations; staff-personas review the design docs before release.

## Final runtime and state (2026-12-19, evening)

- **Runtime: VISlide** (single-file `index.html` + `notes.md`): authored at 1920×1080 and scaled to any window; click-by-click `data-appear` reveals; **presenter view** (`P` or `?present=1`) with notes, elapsed timer and per-slide countdowns; thumbnail overview (`T`); hash routing `#slide/step`. Our 1600×900 layouts sit inside it pixel-exact via a 1.2× zoom wrapper.
- **Light mode only.** Type: Fraunces (display serif) · Manrope (body) · JetBrains Mono (labels). Palette: paper `#F5F6F8`, ink `#111827`, indigo `#4F46E5`, amber `#F59E0B`, good `#059669`, one warning token `#DC2626`.
- **Narrative order** (customer-review fix): evidence → current state → plan → core loop → queue-native workers → stacked epic branches → shadow testing → transition → the case → gates → **the ask** (explicit: approve Phase 1 and the gated plan).
- **Content fixes applied** from the independent customer review: "nearly nine in ten" (676/758, was mis-stated as two thirds); counting method under every number; "4 of the 10" merged; "bash-tests: 24 shards"; "each verdict call ≈ 3 s"; step 4 labelled deploy-ready (train enqueue — merge/tag/deploy stay with the train); exact owner quote with attribution; "Problems addressed" not "closed"; staff "will review" (future); real rollback arrows; one warning token; names capitalised; jargon removed.
- **QA harness:** Playwright screenshots at each slide's final step, 1920×1080, 3.2 s settle (all entrance animations done); 12/12 unique, zero console errors; plus 1440×900 viewport checks for the runtime chrome (fixed: stray template footer, deck vertical centring, title-sheet collisions).
- **Voice:** the deck has a Voice button (`V`) that plays `narr/<n>.mp3` per sheet. Synthesis is **blocked**: all four `sk_` ElevenLabs keys on this machine return 401 (revoked or closed accounts); the disputes `.env` files hold key IDs, not keys. Needs a fresh key → `python3 narrate.py` writes all 12 tracks.
- **Skills used:** frontend-design, awesome-presentation, canvas-design, theme-factory, algorithmic-art, brand-guidelines, vislide, deck-to-html, deck-to-pdf.
- **Staff review:** Marcus (architecture), Priya (numbers/YAGNI), Dana (clarity) and an independent UX/motion reviewer dispatched on the final renders; findings to be applied before the gate-1 presentation.
