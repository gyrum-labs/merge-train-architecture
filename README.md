# merge-train-architecture

Research into how work moves through Gyrum's merge-train — the stage map, the experiments, and two designs: queue-native workers and stacked epic branches. Research EPIC [warp#26344](https://warp.gyrum.ai/items/26344), built on the warp#26100 campaign's measured evidence.

| Folder | Holds |
|---|---|
| `docs/` | the research plan (with the live work checklist), presentation requirements, the talk track |
| `research/` | phase findings and experiment data — starts with the campaign evidence |
| `presentation/` | the HTML deck (VISlide runtime), its notes, the narration script and the Playwright QA harness |
| `src/` | system code — Phase 3 onward |

## View the deck

```bash
cd presentation && python3 -m http.server 8137   # then open http://127.0.0.1:8137/
```

`→`/`Space` reveal the next step, `T` thumbnails, `F` fullscreen, `P` presenter view (notes + timers), `V` voice once `narr/*.mp3` exist.

## Phases (owner-gated)

1. Current-state map — every stage, check, shard, gate and stuck state, from source.
2. Experiments — duplication census, queue time across a real cohort, repo size versus pipeline time.
3. Designs — queue-native workers on the existing runner fleet; stacked epic branches; shadow testing and the per-stage transition.
