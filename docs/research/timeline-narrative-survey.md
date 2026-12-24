# From datapoints to stories: a survey of how systems recap state changes, and a design for Loom's Timeline

Status: research survey and design proposal (beads `loom-bmi`), 2026-12-24.

## Summary

Loom's Timeline today answers one question: *what happened at time t, per
agent?* It draws one swimlane per agent, turns as bars colored by outcome,
artifacts as ticks and violations as diamonds. That is perception only, the
first of Endsley's three levels of situation awareness. Every mature
field this survey looked at (cognitive science, social feeds, messaging,
news, incident tooling, agent dashboards, games, TV and sports, journalism,
control rooms, aviation and clinical handover) puts a curation layer between
the raw event stream and the human, and answers three other questions in
this order:

1. **What changed since I last looked?** A personal watermark, an unread
   divider, a recap sized to the absence.
2. **What matters, and what does it mean?** Episodes instead of events,
   salience ranking, aggregation, cause over symptom, an explicit "why it
   matters" and "what's next".
3. **When can I stop?** An explicit end state ("you're all caught up"), with
   the detailed view one click away for anyone who wants to keep digging.

Convergent findings, each backed by several independent domains:

- **Segment activity into goal-based episodes, hierarchically.** People do
  this automatically, and they place boundaries where goal, place, cause,
  time or actor changes (Event Segmentation Theory). Products converge on the
  same unit under different names: chapters (YouTube, Teams), episodes
  (Splunk ITSI), stories (Watchdog), situations (Stellaris), incidents
  (PagerDuty), topics (Discord).
- **Lead with a short, author-driven recap, then let the reader explore**
  (Segel & Heer's "martini glass"). This is "While you were away" (Twitter,
  Claude Code `/recap`), the pinned live-blog summary (Guardian), the shift
  handover (I-PASS, NASA) and the idle-game return screen.
- **Text plus graphics beats either one alone.** In a 442-person study,
  generated text plus graphics gave 44% better decisions than graphics
  alone, and text alone gave 24% better (Gkatzia et al.). So the story layer
  goes on top of the swimlanes; it does not replace them.
- **Order by attention, not by clock.** Needs you, then failing, then working,
  then done, with done folded into "… N more" (Claude Code agent view,
  Stellaris situation log, ECAM priorities, RimWorld letters).
- **Grey for normal, color for deviation**, and an alarm budget with flood
  collapse, first-out and cause-over-symptom inhibition (ASM High
  Performance HMI, ISA-18.2, EEMUA 191, Airbus ECAM). Today every Loom turn
  is a saturated bar.
- **Separate narrative from evidence.** Smooth stories lower scrutiny
  (narrative transportation), titles dominate what people remember, and LLM
  summaries hallucinate (Apple's paused notification summaries; in the
  BBC's study 51% of AI news answers had significant issues). Mature systems
  therefore compute numbers before writing (Spotify Wrapped, AP Wordsmith),
  link every claim to its source (incident.io, AIS), style AI text
  distinctly (iOS italics) and keep verdicts in the checker, not the prose.

**Recommendation.** Build a story layer in four phases. The first phase is
fully deterministic and needs no LLM. It adds a last-seen watermark,
episodes, a "While you were away" handover sheet, attention-ordered story
cards with templated headlines, grey-normal styling and violation folding.
All of this comes from data Loom already has, and it is the
"deterministic outcome narrative" that `docs/stenographer-spec.md` already
promises but never implemented. LLM narration comes later, as a separate,
opt-in, cited job, because the stenographer is outcome-blind by design (see
§4.3).

---

## 1. Method and limitations

Five research passes ran in parallel:

1. Cognition and narrative visualization research.
2. Social, messaging and news feeds.
3. Operations and AI-agent tooling.
4. Games, media, journalism and safety-critical operations.
5. An inventory of Loom's own data plus timeline UI patterns.

Together they consulted roughly 400 sources: papers, standards, engineering
blogs, product documentation, changelogs, patents and issue trackers.

Limitations:

- **Search budget.** The shared web-search budget ran out partway through,
  and the fetch tool was blocked for many vendor domains. Some claims
  therefore rest on search-result summaries rather than the primary page.
  The researchers checked key primary pages directly where they could.
- **Unverified items.** Items marked *[unverified]* had no confirmed source
  in this pass.
- **Thin coverage.** These areas got little coverage and are worth a
  follow-up:
  - observability tools: W&B Weave, Helicone, New Relic
  - work tools: Jira, Notion AI, Slack AI internals
  - games: Frostpunk alerts, quest-log UX
  - accident analysis: the ICAO Annex 13 report template, Dekker on
    hindsight bias in accident timelines
- **Secondary figures.** Some numbers are secondary citations and are
  flagged where they appear: Iqbal & Horvitz's 10–15 minute resumption
  figure, and Parnin's percentages.

---

## 2. What the research says

### 2.1 How people turn streams into events

- **Event Segmentation Theory.** Observers keep a predictive "event model"
  and perceive a boundary when a prediction fails. They segment at several
  timescales at once, nest the segments hierarchically around goals, and
  remember and learn more when their boundaries match the consensus
  ([Zacks et al. 2007](https://pmc.ncbi.nlm.nih.gov/articles/PMC2852534/);
  [Kurby & Zacks 2008](https://pubmed.ncbi.nlm.nih.gov/18178125/);
  [Zacks, Tversky & Iyer 2001](https://psycnet.apa.org/doiLanding?doi=10.1037%2F0096-3445.130.1.29)).
  Boundaries follow changes in characters' goals, characters, objects,
  location and causes. Film cuts alone do not create them
  ([Zacks, Speer & Reynolds 2009](https://profiles.wustl.edu/en/publications/segmentation-in-reading-and-film-comprehension/)).
- **The event-indexing model** tracks time, space, causality, intentionality
  and protagonist. A shift on any of them costs comprehension effort and
  tends to start a new unit
  ([Zwaan & Radvansky 1998](https://pubmed.ncbi.nlm.nih.gov/9522683/)).
- **Boundaries cause forgetting.** Walking through a doorway flushes the
  prior event model
  ([Radvansky et al. 2011](http://www.communicationcache.com/uploads/1/0/8/8/10887248/walking_through_doorways_causes_forgetting-further_explorations.pdf)).
  A new episode therefore needs a carried-forward "previously…" line.

**For Loom:**

- Add an *episode* level between run and turn.
- Place boundaries at:
  - a goal change (a new prompt topic)
  - a space change (cwd, repo or branch)
  - a causal break (a failure or violation that forces a replan; a failed
    postcondition is literally a prediction error)
  - a time gap
  - a change of protagonist (a different agent, or a human or MCP prompt)

### 2.2 What makes a story memorable

- **Story schema.** Story grammars (setting → initiating event → goal →
  attempt → outcome → reaction) predict what readers recall
  ([Mandler & Johnson 1977](https://eric.ed.gov/?id=EJ154361)).
- **Causal connectivity.** Events with many causal links are recalled far
  better. Immediate recall rose from .62 for events with one causal link to
  .92 for events with five to seven
  ([Trabasso & van den Broek 1985](https://eric.ed.gov/?id=EJ323878)).
- **Two modes of thought.** Bruner's paradigmatic and narrative modes are
  distinct ways of ordering experience
  ([Bruner 1986](https://www.degruyterbrill.com/document/doi/10.4159/9780674029019/html)).
  Loom's contracts and checks are paradigmatic, and the Timeline is where the
  narrative mode belongs.
- **The transportation risk.** Readers absorbed in a story hold more
  story-consistent beliefs and spot fewer "false notes"
  ([Green & Brock 2000](https://pubmed.ncbi.nlm.nih.gov/11079236/)).
  For a monitoring tool this is a hazard: a smooth success story can hide a
  red check.

**For Loom:**

- Give every card the same shape: goal → attempt (key steps) → outcome →
  consequence (effects, checks).
- Rank events by causal connectivity and fold away dead ends.
- Keep violations outside the prose, as badges that cannot be collapsed.

### 2.3 Narrative visualization

- **Martini glass.** It starts with a short author-driven path and then opens
  into reader-driven exploration
  ([Segel & Heer 2010](https://idl.cs.washington.edu/files/2010-Narrative-InfoVis.pdf)).
- **Sequences.** Parallel structure across a sequence helps memory, and
  transitions that change one thing at a time are cheapest to follow
  ([Hullman et al. 2013](https://www.microsoft.com/en-us/research/wp-content/uploads/2016/02/hullman.pdf)).
  People group by shared property before time
  ([Hullman, Kosara & Lam 2017](https://onlinelibrary.wiley.com/doi/10.1111/cgf.13194)).
- **Titles dominate.** A slanted title flips the message viewers take from a
  chart, and recall follows the title rather than the data
  ([Kong et al. 2018](https://experts.illinois.edu/en/publications/frames-and-slants-in-titles-of-visualizations-on-controversial-to/),
  [2019](https://dl.acm.org/doi/abs/10.1145/3290605.3300576)). Titles were
  the most fixated and most recalled element
  ([Borkin et al. 2016](http://olivalab.mit.edu/Papers/07192646.pdf)).
- **Timeline design space.** Brehmer et al.'s design space has three
  dimensions: representation, scale and layout
  ([Timelines Revisited](https://timelinesrevisited.github.io/preprint.pdf)).
  Loom today is linear, chronological and faceted. Bursty agent activity
  suits a *sequential + interim-duration* scale better: turns in order,
  with labelled gaps such as "⋯ 3h idle ⋯".
- **Overview and zoom.**
  - Overview first, zoom and filter, then details on demand
    ([Shneiderman 1996](https://www.cs.umd.edu/~ben/papers/Shneiderman1996eyes.pdf)).
  - Semantic zoom changes the representation, not only the size
    ([Perlin & Fox 1993](https://dl.acm.org/doi/pdf/10.1145/166117.166125)).
  - Degree of interest = a priori importance − distance from focus
    ([Furnas 1986](https://courses.ischool.berkeley.edu/i247/f05/readings/Furnas_GeneralizedFisheyeViews_CHI86.pdf)).
  - More than two disclosure levels at once loses users
    ([NN/g](https://www.nngroup.com/articles/progressive-disclosure/)).
- **Event-sequence analytics** supplies the operations:
  - align on a sentinel event, then rank and filter
    ([LifeLines2](https://www.cs.umd.edu/~ben/papers/Wang2008Aligning.pdf))
  - collapse runs of point events into intervals
    ([EventFlow, Monroe et al. 2013](https://www.cs.umd.edu/~ben/Monroe2013Temporal.pdf))
  - summarize pathways and their outcomes (Outflow)
- **Storylines.** Storyline charts (xkcd's "Movie Narrative Charts", then
  [Tanahashi & Ma 2012](https://ieeexplore.ieee.org/document/6327274/) and
  StoryFlow) draw entities as lines that converge when they interact.
  [Ogawa & Ma](https://vis.cs.ucdavis.edu/papers/softvis_storylines.pdf)
  applied the idea to developers.

### 2.4 Situation awareness, change awareness, resumption

- **Endsley's levels.** Level 1 is perception, Level 2 comprehension and
  Level 3 projection. Design guidance: organize around goals, present Levels
  2 and 3 directly, keep a global overview, and remove clutter
  ([Endsley 1995](https://journals.sagepub.com/doi/10.1518/001872095779049543);
  [Endsley 2001](https://www.researchgate.net/profile/Mica-Endsley/publication/238653506_Designing_for_situation_awareness_in_complex_system/links/542b1ada0cf29bbc126a7f35/Designing-for-situation-awareness-in-complex-system.pdf)).
- **Change blindness and change awareness.** People miss large changes they
  were not attending to
  ([Simons & Rensink 2005](https://www.cs.ubc.ca/~rensink/publications/download/S&R-TICS-05a.pdf)),
  so tools must mark changes explicitly. Change awareness means tracking
  what others changed asynchronously
  ([Tam & Greenberg 2006](https://grouplab.cpsc.ucalgary.ca/grouplab/uploads/Publications/Publications/2006-ChangeAwareness.IJHCS.pdf)).
  Workspace awareness asks who, what and where, plus history
  ([Gutwin & Greenberg 2002](https://link.springer.com/article/10.1023/A:1021271517844)).
- **Resumption needs a cue.** Suspended goals decay, and resuming them needs
  a cue that exists both at suspension and at resumption
  ([Altmann & Trafton 2002](http://act-r.psy.cmu.edu/wordpress/wp-content/uploads/2012/12/6ema_jgt_2002_a.pdf)).
  Programmers rebuild context slowly after interruptions: as cited by later
  papers, they began editing within a minute of resuming only about 10% of
  the time ([Parnin & Rugaber 2011](https://link.springer.com/article/10.1007/s11219-010-9104-9)).
  Supervising many agents is a constant-interruption job, so every agent
  card needs a "where it left off" cue.

### 2.5 Generating the text, and keeping it honest

- **Update summarization.** "While you were away" is exactly the TAC
  update-summarization task: summarize set B assuming the reader already
  knows set A
  ([TAC 2008](https://tac.nist.gov/publications/2008/additional.papers/update_summ_overview08.proceedings.pdf)).
  TREC Temporal Summarization adds penalties for latency and redundancy
  ([TREC 2013](https://trec.nist.gov/pubs/trec22/papers/TS.OVERVIEW.pdf)).
- **Text versus graphics: the head-to-head evidence.**
  - In neonatal intensive care, text descriptions supported better
    decisions than graphs, even though clinicians preferred the graphs
    ([Law et al. 2005](https://doi.org/10.2196/medinform.5186)).
  - BT-45, which turned 45 minutes of ICU data into text, nearly matched
    human-written text. It failed mostly on "no action" and "sensor error"
    cases
    ([Portet et al. 2009](https://staff.um.edu.mt/albert.gatt/pubs/bt45-aij.pdf)).
  - Text plus graphics gave 44% better decisions than graphics alone
    ([Gkatzia et al.](https://arxiv.org/abs/1606.03254)).
  - Storytelling helps comprehension of a known message
    ([Shao et al. 2024](https://arxiv.org/abs/2402.12634)). It does not
    reliably help recall
    ([Zdanovic et al. 2022](https://dl.acm.org/doi/abs/10.1145/3498366.3505755)),
    and it can reduce exploration
    ([Boy et al. 2015](https://eagereyes.org/blog/2015/conference-report-chi-2015)).
- **Faithfulness.**
  - Abstractive summarizers hallucinate, and entailment measures track
    faithfulness better than ROUGE
    ([Maynez et al. 2020](https://aclanthology.org/2020.acl-main.173/)).
  - AIS requires every claim to be attributable to an identified source
    ([Rashkin et al. 2023](https://aclanthology.org/2023.cl-4.2/)).
  - Claim-level citation alignment calibrated trust better than coarse
    citations ([PaperTrail](https://arxiv.org/pdf/2602.21045)).
  - Cognitive forcing functions reduce overreliance on AI, but users like
    them less
    ([Buçinca et al. 2021](https://www.eecs.harvard.edu/~kgajos/papers/2021/bucinca21trust.pdf)).
- **Agent-trace sensemaking.**
  - Atlas frames post-run review at three levels (goal, decision, artifact)
    and reported lower workload
    ([arXiv 2610.30548](https://arxiv.org/abs/2610.30548)).
  - AgentLens summarizes agent behaviour hierarchically
    ([arXiv 2402.08995](https://arxiv.org/html/2402.08995)).
  - ReTrace warns that plain summarization "collapses provenance".

---

## 3. Pattern catalog across domains

Each family below lists patterns seen independently in several domains,
with the Loom mapping. "Det." marks patterns that need no LLM.

### 3.1 The unit of story: episodes and chapters

| Pattern | Seen in | Loom mapping |
|---|---|---|
| Goal-based hierarchical segments | EST; Atlas (goal → decision → artifact) | run → **episode** → turn → step (det.) |
| Quiet-gap episode break | Splunk ITSI (breaks after 2h of quiet; title from the first event) ([docs](https://help.splunk.com/en/splunk-it-service-intelligence/splunk-it-service-intelligence/detect-and-act-on-notable-events/4.21/event-aggregation/about-the-default-aggregation-policy-in-itsi)) | New episode after N idle minutes (det.) |
| Chapters you can jump to; human chapters override automatic ones | YouTube chapters; Teams recap chapters ([MS Learn](https://learn.microsoft.com/en-us/microsoftteams/privacy/intelligent-recap)) | Automatic boundaries plus human-named episodes, matching Loom's human-over-inferred authority model |
| Topics with prev/next | Discord summaries ([TechCrunch](https://techcrunch.com/2023/03/09/discord-updates-its-bot-with-chatgpt-like-features-rolls-out-ai-generated-conversation-summaries-and-more)) | Prev/next episode arrows |
| Lifecycle grouped into one item | Temporal Event Groups ([blog](https://temporal.io/blog/the-dark-magic-of-workflow-exploration)) | A step plus its effects is one item |
| Checkpoints as milestones | Replit checkpoints; Figma named versions | A commit or push ends a chapter (det.) |
| One card per thread | Stellaris Situation Log rework ([DD #417](https://forum.paradoxplaza.com/forum/developer-diary/stellaris-dev-diary-417-situation-log-updated.1918530/page-6)) | A violation, its retries and its fix share one card |

### 3.2 Selection: sifting and salience

| Pattern | Seen in | Loom mapping |
|---|---|---|
| **Story sifting**: declarative patterns over an event database, matched incrementally | Ryan's curationist emergent narrative ([eScholarship](https://escholarship.org/uc/item/1340j5h2)); Felt ([PDF](https://mkremins.github.io/publications/Felt_SimpleStorySifter.pdf)); Winnow ([AIIDE](https://cdn.aaai.org/ojs/18903/18903-52-22669-1-2-20211004.pdf)) | Named patterns (see §5.4), each match becoming a story beat (det.) |
| Priority-ordered "remarkable" heuristics; numbers computed before the LLM writes | Spotify Wrapped Archive ([Spotify Eng](https://engineering.atspotify.com/2026/3/inside-the-archive-2025-wrapped)) | Key-moment ranking; templated numbers |
| Affinity × weight × decay ranking; old stories resurface ("bumping") | Facebook EdgeRank ([Wikipedia](https://en.wikipedia.org/wiki/EdgeRank)) | Importance score with decay; a resolved thread drops, a reopened one returns |
| Top/Latest toggle; Top by default after a long absence | Twitter 2016–2018 ([TechCrunch](https://techcrunch.com/2018/10/31/twitter-chronological-button)) | "Top" (salience) vs "Latest" (river) (det.) |
| Confidence-bounded ranking | Reddit "Best" (Wilson lower bound) | Rank agents and contracts by the Wilson lower bound of their pass rate, so 2/2 doesn't outrank 95/100 (det.) |
| Biggest swings captioned | LoL gold graph, the Turnpoint tool ([GitHub](https://github.com/Jaspyplayz/League-Web-App)); win-probability charts ([Wharton](https://wsb.wharton.upenn.edu/a-paradox-of-blown-leads-rethinking-win-probability-in-football/)) | Per-run health line with the 1–3 biggest swings captioned |
| Crowd reaction as a highlight signal | Twitch-chat highlight detection ([Fu et al. 2017](https://arxiv.org/pdf/1707.08559)) | **User reaction**: an interrupt, a "no", a re-prompt marks a highlight (det.) |
| Natural-language "signals" extracted from every trace | Laminar Signals ([docs](https://laminar.sh/docs/guides/signals)); LangSmith Insights; Braintrust Topics | Later: user-defined patterns ("stuck in a retry loop") |
| Avoid celebratory framing on bad outcomes | Facebook Year in Review, "inadvertent algorithmic cruelty" ([Meyer](https://meyerweb.com/eric/thoughts/2014/12/24/inadvertent-algorithmic-cruelty/)) | Tone follows outcome; never "🎉" on a run with violations |
| Avoid bias toward legible peaks | Photo Memories critique ([Former Things](https://formerthings.substack.com/p/the-externalization-of-memory-part)) | Quiet, correct work still gets a one-line "done" row |

### 3.3 Aggregation and collapse

| Pattern | Seen in | Loom mapping |
|---|---|---|
| Actor–verb–object aggregation ("X and 12 others", "pushed 5 commits") | Facebook Open Graph aggregations; batching patents ([US10728201](https://image-ppubs.uspto.gov/dirsearch-public/print/downloadPdf/10728201)); GitHub feed | "codex-2 edited 14 files in internal/server, pushed 2 commits" (det.) |
| Typed card layouts (number / item / list) | Facebook Open Graph aggregation layouts | Number card ("41 tool calls, 0 violations"), item card (the one notable step), list card |
| Collapse routine runs into intervals | EventFlow simplification; Figma "3 autosave versions"; OpenHands condenser (keeps first N and last M) ([docs](https://docs.openhands.dev/sdk/arch/condenser)) | "explored auth/ (23 reads)"; "7 routine turns" (det.) |
| Collapse the middle, keeping head, tail and salient items | GitHub "N hidden items" | Keep the first and last turns and every violation visible |
| **Known failure**: hidden content can't be searched; deep links don't expand; no "load all" | GitHub community #112603, #7370, #5119 | Collapsed content stays searchable; deep links expand it automatically; "expand all" exists |
| Cross-actor clustering by object | Google News Full Coverage; Techmeme lead story with related links | Entity clusters: every agent's touches of `auth.go` (needs repo and path normalization) |
| Rule-based grouping with visible rules | BigPanda correlation log; Moogsoft similarity to a seed alert | Violations grouped by contract + file + time gap, showing which rule grouped them |

### 3.4 Catch-up: "what changed since I looked?"

| Pattern | Seen in | Loom mapping |
|---|---|---|
| Per-user watermark; unseen changes highlighted | Google Docs blue dot; Reddit new-comment highlight (paid since 2010); Zoho "since my last visit" | `last_seen` per user (det.) |
| Unread divider; "N new" chip; jump buttons with counts (@, ♥) | Telegram, WhatsApp, Slack | "Since 14:02" line on the axis; jump buttons "⚠ 3 next violation", "⏹ 1 next abort" (det.) |
| Recap sized to the absence | Twitter While You Were Away ([blog](https://blog.twitter.com/en_us/a/2015/while-you-were-away-0.html)) | One line after 10 minutes away; a full sheet overnight (det.) |
| Recap gating: minimum activity, never twice in a row, length cap | Claude Code session recap (≥3 turns, ≤400 chars, after 3 minutes unfocused) ([docs](https://code.claude.com/docs/en/interactive-mode)) | The same gates on the handover sheet |
| Show only the new atoms | Circa ([journalism.co.uk](https://www.journalism.co.uk/how-circa-s-mobile-first-approach-breaks-down-stories-into-atomic-units-of-news/)); Guardian "since your last visit" bullets | Show returning users only the beats added since `last_seen` (det.) |
| Forward-looking recap of open threads only | TV "previously on" ([Mittell](https://bpb-us-e2.wpmucdn.com/sites.middlebury.edu/dist/1/2557/files/2013/02/Mittell-Previously-On.pdf)) | On opening an agent: only the open threads (failing contracts, pending questions); always after an interrupt or abort |
| Structured handover | I-PASS (−23% medical errors, −30% preventable adverse events; [NEJM 2014](https://www.nejm.org/doi/full/10.1056/NEJMsa1405556)); SBAR; NASA (read the log, then about 5 minutes of targeted questions; [Patterson & Woods](https://pubmed.ncbi.nlm.nih.gov/12269342/)); Piper Alpha (a removed valve not handed over; [IChemE](https://abrisk.co.uk/wp-content/uploads/2023/02/2018-LPB261_pg14-Piper-Alpha-Shift-handover.pdf)) | Handover schema: severity → summary → actions → **half-done work** → acknowledge; an "ask this agent" button |
| Return ceremony tied to the next decision | Idle-game offline-progress screens ([gamedesign.gg](https://gamedesign.gg/articles/idle-and-incremental-game-design/)) | The sheet ends in the next decision: approve, reply, review |
| Explicit end state, stated honestly | Instagram "You're all caught up" (opaque about scope; [9to5Mac](https://9to5mac.com/2018/07/02/instagram-youre-all-caught-up-feature/)); GitHub Done | "✓ That's every turn that ended since 11:30. 2 agents still running; 3 turns not yet summarized." (det.) |
| Peek before attach | Claude Code agent view (Space: latest output or pending question, reply inline) ([docs](https://code.claude.com/docs/en/agent-view)) | Card → peek → turn → raw transcript |

### 3.5 The story card's grammar

| Pattern | Seen in | Loom mapping |
|---|---|---|
| Story grammar: goal → attempt → outcome → consequence | Mandler & Johnson; Devin Task → Plan → PR → Summary ([docs](https://docs.devin.ai/release-notes/2025)) | The card skeleton |
| BLUF and inverted pyramid; text can be cut from the bottom | Journalism, the military ([BLUF](https://en.wikipedia.org/wiki/BLUF_(communication))) | Headline, then one BLUF line, then details |
| "Why it matters", "What's next", "Go deeper" | Axios Smart Brevity ([site](https://www.smartbrevity.com/what-is-smart-brevity)) | Fixed card fields |
| Facts kept separate from viewpoint and disagreement | Semafor's Semaform | "What happened" (effects) / "Agent's claim" (its final message) / "Room for disagreement" (failed and unchecked checks) |
| Outcome first, chronology last, for bad outcomes | Google SRE postmortem ([App. D](https://sre.google/sre-book/example-postmortem/)); NTSB report structure | An incident-report lens for aborted or violated episodes |
| SA Level 2 ("means") and Level 3 ("next") lines | Endsley; Rootly/incident.io "next step" | "Means: looping on the same failing test"; "Next: waiting for your approval" |
| Lead with intent; mark drift | Commander's intent (subordinates' actions matched intent in only 53% of episodes; [study](https://www.coloradofirecamp.com/safety-drill/commanders-intent-study.htm)) | Episode goal = the user's prompt; later, mark drift against it |
| Fixed status vocabulary, with the time of the next update | Statuspage (investigating / identified / monitoring / resolved) | running / needs-you / review / done / aborted / interrupted; stale "running" visibly ages |
| A pinned living summary updated in place, key moments below | Rootly AI Timelines (checked every 5 minutes plus on key changes; [changelog](https://rootly.com/changelog/catch-up-on-any-incident-in-seconds-with-ai-timelines)); Guardian pinned post (standard size, with updates visible beneath; [case study](https://anapradas.com/pinned-posts)) | A per-run "story so far" card |

### 3.6 Prioritization and attention budget

| Pattern | Seen in | Loom mapping |
|---|---|---|
| Sections by urgency; done folded | Claude Code agent view; Stellaris; tmux-agent-status; Conductor | Needs you → Failing → Pinned → Working → Done (… N more) → Findings (det.) |
| Valence-colored, dismissible letter stack; only decisions interrupt | RimWorld letters ([wiki](https://rimworldwiki.com/wiki/Events)) | A rail: good / neutral / bad / threat; only waiting-on-user and destructive effects interrupt |
| Grey normal, color for abnormal, never color alone | ASM Consortium High Performance HMI ([white paper](https://process.honeywell.com/content/dam/process/en/documents/document-lists/doc_asm-consortium/white-papers/February%2028%202011%20-%20Why%20Gray%20Backgrounds%20for%20DCS%20Operating%20Displays.pdf)); EPRI | Successful turns muted; saturated color plus shape only for deviations (det.) |
| Alarm budget and flood handling | ISA-18.2 (flood above 10 alarms per 10 minutes); EEMUA 191 (about 5/15/80% high/medium/low) ([ABB](https://library.e.abb.com/public/d2e3481bf04b7f42c1257d7800479b2d/3BUS095593_LR_B_en_Symphony_Plus__Alarm_Management_for_power_generation.pdf)) | More than about 10 violations per 10 minutes collapses into one flood card (det.) |
| First-out; cause-over-symptom; phase inhibition | ISA-18.2; Airbus ECAM (QF32: 43 messages in 60 seconds; [RAeS](https://www.aerosociety.com/news/exclusive-qantas-qf32-flight-from-the-cockpit/)) | Root violation first, consequences folded under it; end-of-turn checks deferred while the turn runs (det.) |
| Rationalization: every alarm names the action it requires | ISA-18.2 | Each check kind has a "what should the human do"; checks with none become passive findings |
| Shelving with a reason and an expiry | ISA-18.2 | "Ignore *tests pass* for agent X for 2h: WIP spike" |
| Relevance filtering; purge stale notices | NOTAM reform after AC759 (the closure was on page 8 of 27; [Wikipedia](https://en.wikipedia.org/wiki/Air_Canada_Flight_759)) | Stale or superseded violations expire into the archive |
| Batched digests with break-through exemptions | Fitz et al. 2019 ([PDF](https://static1.squarespace.com/static/57a40c19414fb54f51f8095f/t/614a55faa7b89e25f4e48ad1/1632261627146/2019+Fitz+Batching.pdf)): 3×/day helped, hourly didn't, none at all raised anxiety; Facebook batching patents; LinkedIn's central notification arbiter | 2–3 scheduled digests a day; violations and needs-you break through; a notification is dropped if the user already opened that turn |

### 3.7 Navigation

| Pattern | Seen in | Loom mapping |
|---|---|---|
| Martini glass | Segel & Heer | Handover sheet (stem) → story feed and swimlanes (bowl) |
| Semantic zoom, at most two levels visible | Pad/Pad++; NN/g | 7d = episode headlines; 24h = cards; 6h/1h = turns; zoomed in = steps; breadcrumb Story › Episode › Turn |
| Several lenses over one dataset, preference remembered | Temporal (Compact / Timeline / Full History); Laminar (Transcript by default); Buildkite | **Story** / **Timeline** (today's swimlanes) / **Raw** |
| Story tray of actors, sequential playback | Instagram Stories (segmented progress bar, tap for next post, swipe for next person) ([Fast Company](https://www.fastcompany.com/3062564/instagram-stories-is-better-designed-than-snapchat-even-if-it-looks-like-a-knockoff)) | An agent tray with lit rings for unseen turns; play an agent's turns since last seen |
| One card per conversation, swipe to triage | Slack Catch Up ([TechRadar](https://www.techradar.com/pro/slacks-new-feature-wants-you-to-swipe-right-on-all-those-unread-alerts)) | Keyboard catch-up mode: `j/k` move, `e` reviewed, `r` reply |
| Scrub a summary graph to sync detail | LoL 5.9 (hover the gold graph to see the map state; [Leaguepedia](https://lol.fandom.com/wiki/Patch_5.9)); Devin (later events greyed) | Scrubbing the run's health line syncs the detail pane |
| Entity pages and a second axis | Dwarf Fortress Legends; "Chronicles" auto-wiki ([ACM](https://dl.acm.org/doi/fullHtml/10.1145/3555858.3555909)); Google Photos and Apple Photos knowledge graph | File, branch, check and agent pages; entity names in cards are links |
| Convergence of entities | Storyline charts | Agents converge when touching the same file or repo; start with simple connector arcs |
| Fleet-health grid | Airflow grid; small multiples; sparklines ([Tufte](https://www.edwardtufte.com/notebook/sparkline-theory-and-practice-edward-tufte/)) | An agents × last-N-turns strip; a sparkline per agent |
| Shortcuts | Buildkite (`f` go-to-failure, `j` follow) | `n` next violation, `f` follow live, `u` first unread |
| Director mode | Esports observers ([SVG](https://www.sportsvideo.org/2019/12/06/esports-production-summit-how-observers-and-remi-define-the-breakout-era-of-live-esports-production/)); DirCast ([arXiv](https://arxiv.org/pdf/2610.31734)) | Optionally auto-focus the agent having its most consequential moment |

### 3.8 Trust and provenance for generated text

| Pattern | Seen in | Loom mapping |
|---|---|---|
| Numbers computed before the LLM writes; templates for facts | AP Wordsmith (about 300 → 4,400 earnings stories); Spotify Wrapped ("models are terrible at math") | Headline and counts filled from the DB, never generated (det.) |
| Every sentence links to its evidence | incident.io "What we checked"; Braintrust Patterns; Tilda ([MSR](https://www.microsoft.com/en-us/research/wp-content/uploads/2018/11/cscw_tilda-2.pdf)) | The narrator emits `[{sentence, seqs[]}]`; seqs validated; unsupported sentences greyed or dropped |
| AI text styled differently; can be disabled | iOS 18.3 italics after the BBC complaints ([TechRadar](https://www.techradar.com/phones/apple-quietly-fixes-a-major-apple-intelligence-bug)) | Italic or badged narrator text; a "deterministic" badge where no LLM was involved |
| Never put an AI summary under a ground-truth source's authority | Apple / BBC; Community Notes (context attached to the item) | "Tests passed" comes only from the checker; violations attached under the contract claim |
| Summaries as derived overlays; the raw log is never mutated | OpenHands `Condensation` events; FireHydrant regenerate | Narrations are separate rows, regenerable, keyed by prompt version |
| Generate only where it helps | Gmail Gemini cards (long threads only) | Narrate only episodes above N steps or with violations; trivial turns get a templated line |
| Measure trust | incident.io (63% of suggested summaries accepted as-is, 26% edited first); Spotify LLM judge on ~165k samples | Track narrator accept, edit and thumbs-down rates; judge a sample of narrations |
| Summaries that restate the diff, or polish risky work | Critiques of Copilot PR summaries ([prlens](https://prlens.dev/guides/how-to-review-copilot-coding-agent-pull-requests)) | The prompt asks for *why* and *risk*, not a list of files |

---

## 4. Loom today: what the data supports

From a read-only inventory of `internal/trajectory`, `internal/server` and
the docs.

### 4.1 What exists

- **runs** (`trajectory_store.go:17-37`): agent, site, kind, session,
  transcript path, native session `title`, and started/ended timestamps.
- **turns** (`:40-57`): `prompt` (redacted, clipped to 4 KiB),
  `prompt_source` (terminal or mcp), `outcome`
  (running/done/aborted/interrupted), `summary` (*the agent's own final
  message*, not LLM-written), `cwd`, `git_branch`, `permission_mode`,
  `transcribed_at`. The title is built at read time from the first line of
  the prompt, falling back to the session title (`steno_request.go:468-477`).
- **steps** (`:60-72`): tool, target, input clip, `ok`, `exit_code`,
  duration, error clip.
- **effects** (`effects.go:12-17`): `file_write`, `file_edit`, `exec`,
  `git_commit` (sha, and repo only for `git -C`), `git_push`, `fetch`. They
  are recorded only for successful steps.
- **contracts and checks** (`contracts.go`): six kinds; inferred vs human
  authority; results pass/fail/unknown/n/a/review, each with `evidence_seq`
  and a reason.
- **events** (`events.go`, with FTS): send/ask/reply, activity, cwd, title,
  tag, session start/end, turn_start/turn_end, step, artifact, violation,
  probe, transcribed, settings.
- **APIs**: `/api/v1/turns` (with since/until/outcome/agent/run filters, max
  500), `/turns/{id}`, `/artifacts` (max 1000), `/checks`, `/events`
  (FTS), `/events/stats` (fixed 24h window), plus MCP equivalents
  (`agent_timeline`, `get_turn`, `list_artifacts`, `list_violations`, …).
- **Timeline UI** (`web.go:301-361`): pages up to 2,000 turns and 3,000
  artifacts, buckets overlapping marks at 3 px, refreshes every 30 s, and
  persists only `loom.tlRange`.

### 4.2 Gaps a story layer needs

1. **Episodes.** Nothing groups turns above the run, and a run is a
   transcript file, not a semantic unit.
2. **Headlines.** There is no "what happened" line. `summary` is the raw
   final message (up to 4 KiB, often long), and the title is the first line
   of the prompt.
3. **Last-seen and read state.** None exists, and there is no user identity
   beyond `human:web`.
4. **Repo identity.** `events.repo` is never set for trajectory events.
   There is no remote or worktree root, and paths are site-local.
5. **Cross-agent relations.** Nothing records that two agents touched the
   same file or branch. It can be derived with SQL, but only once paths are
   normalized.
6. **Thin effects.** There are no diff sizes or ± lines, no commit messages,
   and no "tests passed" semantics; tests are just `exec` with an exit
   code.
7. **"Needs you" state.** Waiting on a permission prompt or a question is
   not a turn outcome; only `activity` events exist.
8. **Importance score.** None exists to drive key moments.
9. **Aggregation endpoints.** There are none for sparklines or per-file
   touch counts.
10. **Prose-to-evidence links.** Nothing maps a sentence to the events
    behind it.

### 4.3 The design constraint: the stenographer is outcome-blind

The stenographer sees steps but never results, exit codes or the final
message. Goal, intent and category fields were deliberately removed
(`docs/stenographer-spec.md:223`, enforced by `steno_test.go`). The final
message and tool outputs never leave the head (`docs/trajectories.md`,
Privacy). The same spec says the outcome narrative is *"assembled
deterministically from effects and checks plus the agent's own final
message. It doesn't cost an extra LLM call."* (`stenographer-spec.md:230`).
That narrative is not implemented.

So:

- **Phase 1 should build that deterministic narrative.** It needs no
  privacy change and no tokens, and it already contains most of the value.
- **LLM narration must be a separate "narrator" job**, not a stenographer
  feature. Because it would see outcomes, it needs its own opt-in switch,
  its own privacy note and its own token budget. Keeping it separate
  preserves the stenographer's blindness guarantee, which protects the
  contract inference from being shaped by the outcome.

---

## 5. Proposed design: a Story layer for the Timeline

### 5.1 Surfaces (martini glass)

```
┌ Timeline ─ [Story] [Timeline] [Raw] ── since 11:30 ▾ ── Top|Latest ── ✓ caught up ┐
│ fleet  codex@node-c ▁▃▇▅ ●needs you   claude@node-a ▂▂▃▁ ●working   kishan… ▁▁▁ ○idle │
├─────────────────────────────────────────────────────────────────────────────────────┤
│ WHILE YOU WERE AWAY (3h 12m) · 4 agents · 11 turns · 2 need you · 1 violation open   │
│  ⚠ NEEDS YOU   codex@node-c   waiting for approval to run migration      [peek][go]  │
│  ✗ FAILING     claude@node-a  "tests pass" failed after push to main      [peek][go]  │
│  ◐ HALF-DONE   claude@node-a  3 files edited, not committed (auth/)        [peek]     │
│  ✓ DONE        8 turns across 3 agents · 4 commits · 1 push        [… 8 more]        │
│  ✓ That's every turn that ended since 11:30. 2 agents still running.     [dismiss]   │
├─────────────────────────────────────────────────────────────────────────────────────┤
│ STORY FEED (episodes, attention-ordered, then newest)                                │
│  ┌ ✗ claude@node-a · seamstress · main ───────────────────────── 13:58–14:41 ┐     │
│  │ Moved session auth to JWT; pushed; 2 of 14 checks fail                      │     │
│  │ Why it matters: push to origin/main with postcondition "tests pass" failing │     │
│  │ Goal  "move session auth to JWT" (your prompt, 13:58)                       │     │
│  │ Key moments  14:10 edited auth.go ×6 · 14:31 go test FAIL · 14:38 push       │     │
│  │ Left off  "Tests fail on TestRefresh; want me to revert?" (14:41)           │     │
│  │ 3 turns · 41 steps · 9 files · 1 commit · 1 push   ▕▁▂▅▇▃▏   [peek] [open]  │     │
│  └──────────────────────────────────────────────────────────────────────────────┘     │
│  ┌ · codex@node-b · mmcr-platform ── 7 routine turns, all checks pass ── [expand] ┐  │
└─────────────────────────────────────────────────────────────────────────────────────┘
```

1. **Fleet strip** (always visible, Endsley's "global overview"). One row
   per agent: name, sparkline of turns per hour with failure marks, and a
   status dot from the fixed vocabulary. Clicking a row filters the feed.
2. **Handover sheet: "While you were away".** It appears when the user
   returns after at least about 15 minutes away and at least one turn has
   ended since `last_seen`. It is never shown twice in a row and is capped
   at about 7 rows. Its schema follows I-PASS and SBAR:
   - severity sections: needs you → failing → half-done → done
   - one line per item
   - the next decision on each row
   - an honest end-state line

   Short absences get a single line instead.
3. **Story feed.** Episode cards, attention-ordered and then newest first.
   Routine episodes fold into one-line rows. A "since your last visit"
   divider sits in the feed.
4. **Lenses.** **Story** (above), **Timeline** (today's swimlanes, restyled
   grey-normal, with episode bands as background ranges and the last-seen
   line on the axis) and **Raw** (the event log). The chosen lens is
   remembered.

### 5.2 Episode segmentation (deterministic first)

Turns of one agent are consecutive members of an episode until one of
these breaks it, in priority order:

1. A human-named episode boundary (override).
2. An idle gap over 30 minutes. This is configurable; ITSI's default is 2h.
3. A change of `cwd` root or `git_branch`.
4. A `git_push`, which closes the episode as a chapter end.
5. A change of `prompt_source` (terminal vs mcp, i.e. a different
   protagonist).
6. *(Later)* low lexical overlap between consecutive prompts (Jaccard over
   prompt tokens). This needs no LLM, but it should be tuned against
   labelled boundaries first.

Episode title (templated, outcome first): `<verb phrase from the effects>`
+ `; <check delta>`. For example, "Edited 9 files in internal/server,
pushed; 2 of 14 checks fail". The goal line is the first prompt line of the
episode's first turn, quoted and attributed ("your prompt, 13:58"), never
paraphrased in phase 1.

### 5.3 Story card specification

| Field | Source | Notes |
|---|---|---|
| Status badge | outcome + checks + activity | Fixed vocabulary, with color **and** a glyph |
| Headline | template over effects and checks | ≤ 80 chars, past tense, outcome first, counts not adjectives |
| Why it matters | rules: push + failing check; shared file with another agent; destructive command; aborted after N steps | One line; omitted when no rule fires |
| Goal | first prompt line (quoted) | Commander's intent |
| Key moments | sifter matches + importance (§5.4) | ≤ 5 chips, each a deep link to a step or effect |
| Left off | last final message, or the pending question; last file touched | The resumption cue |
| Box score | counts: turns, steps, files, commits, pushes, checks | Number-card style |
| Sparkline | steps per 5 minutes, failures marked | Inline SVG |
| Violations | checks with result `fail` | Non-collapsible badges, attached under the contract text, first-out folded |
| Provenance | "deterministic" badge, or narrator model + job | Phase 3 adds per-sentence links |

### 5.4 Story sifters and importance

Sifters are named, declarative patterns over turns, steps, effects and
checks. They are matched incrementally as ingest proceeds, and each match
is stored as a *beat* (an id, the pattern, and the seqs it covers) that
cards and recaps can cite.

| Sifter | Pattern |
|---|---|
| `flailing` | ≥ 3 cycles of edit(file F) → exec fails within one episode |
| `shipped-red` | `git_push` while the episode has an open failed check |
| `collision` | two agents write the same normalized path within 10 min |
| `abandoned` | turn aborted or interrupted after > 20 steps |
| `half-done` | file edits with no later commit, at episode end |
| `destructive` | exec matching `rm -rf`, `git push --force`, `git reset --hard`, `DROP` |
| `recovered` | first passing run of a check that failed earlier in the episode |
| `user-veto` | the user interrupted, or the next prompt starts with "no", "stop", "revert" or "undo" |
| `long-turn` | turn duration > p95 for that agent |

Importance = sum of the beat weights, using roughly the EEMUA priority
mix. Example weights: destructive 10, shipped-red 9, user-veto 8,
collision 7, flailing 6, abandoned 5, push 4, commit 2, recovered 2,
routine 0. The score is multiplied by a decay since `last_seen`, and
pinned items always surface. A card shows its top beats, and everything
else folds.

### 5.5 Alarm handling rules

- **Flood**: more than 10 violations in 10 minutes for one agent becomes one
  flood card ("14 violations, first: `tests pass` at 14:31").
- **First-out**: within an episode, show the earliest failed check per
  contract and fold the repeats under it.
- **Phase inhibition**: end-of-turn postconditions are not shown as failing
  while the turn is still `running`.
- **Cause over symptom**: when a turn aborts for infrastructure reasons (a
  dead pane, a lost transcript), suppress its "missing effect" failures.
- **Rationalization**: each check kind documents the human action it asks
  for. Kinds with none are shown as findings, not alarms.
- **Shelving**: a per-agent, per-contract mute with a reason and an expiry,
  logged as an event.

### 5.6 Visual language

- Done turns are grey. Running is a muted blue outline. Saturated color is
  reserved for needs-you (amber), failing and violations (red) and
  destructive actions (magenta). Each also carries a glyph (⚠ ✗ ◐ ✓ ·), so
  color is never the only signal.
- Labelled gap breaks ("⋯ 3h idle ⋯") replace empty axis space in the Story
  lens.
- The vertical feed is an `<ol>` with `<time>` elements, which makes it the
  accessible alternative to the canvas-like swimlanes. The 30 s refresh must
  not steal focus or announce through a live region.

### 5.7 Narrator (phase 3, opt-in)

- **Separation.** A separate job with its own switch, budget and privacy
  note. It may read prompts, final messages and step results; the
  stenographer stays blind.
- **Scope.** It narrates *sifted beats and episode facts*, not raw logs (the
  "overgenerate and curate" principle). It runs only on episodes above a
  size threshold or with violations.
- **Output.** `[{sentence, seqs[]}]` plus at most one "means" line and one
  "next" line. Every seq must exist and fall inside the episode. Unsupported
  sentences are dropped. Numbers come only from templates.
- **Presentation.** Italic, badged with the model and job, regenerable,
  stored as overlay rows, and never shown in place of the checker's
  verdict.
- **Quality.** Track accept, edit and reject rates, and judge a sample of
  narrations for faithfulness (an entailment check against the beat's
  records).

---

## 6. Roadmap

Each phase is useful on its own.

**Phase 1: deterministic story layer (no LLM, no privacy change)**
- `last_seen` per browser in `localStorage`, plus a server-side
  per-token watermark later; a "since" line on the axis and jump buttons.
- Episode segmentation rules (§5.2), computed in Go; `GET
  /api/v1/episodes?since=&agent_id=`.
- Templated headline, why-it-matters rules, goal, left-off and box score.
- Handover sheet and story feed, with a Story/Timeline/Raw lens switch.
- Grey-normal restyle of the swimlanes; episode bands; violation first-out
  folding and flood cards.
- This fulfils the deterministic "outcome narrative" in
  `stenographer-spec.md:230`.

**Phase 2: sifters, importance and navigation**
- The sifter engine with the §5.4 patterns, a beats table, an importance
  score and key-moment chips.
- Repo and path normalization: worktree root and remote per cwd, captured at
  discovery. This enables `collision` and entity pages.
- An aggregation endpoint (per-agent buckets) for sparklines and the fleet
  strip.
- Richer effects: ± lines per file edit, commit subject, test-run
  pass/fail from known runners.
- A "needs you" state from activity plus the pending-question detection
  Loom already uses for agent activity.
- Keyboard catch-up mode (`j/k/e/r`, `n` next violation, `u` first unread).
  Entity pages for files and branches.

**Phase 3: narrator and digests**
- The opt-in narrator (§5.7), with per-sentence provenance and trust
  metrics.
- A pinned "story so far" per run, rewritten in place on episode
  boundaries.
- Two or three scheduled digests a day (MCP-readable, and optionally
  pushed), with break-through for needs-you and destructive beats.

**Phase 4: exploration extras**
- Storyline convergence view (agents as lines that meet on shared files or
  repos).
- Per-run health line with captioned swings and scrub-to-sync.
- Director mode, an incident-report lens for failed episodes, and
  align-on-sentinel ("what led up to violations?").

---

## 7. Risks and open questions

- **Over-smoothing.** Stories hide errors, a documented effect (§2.2). Hence
  the badges that cannot be collapsed, the "Room for disagreement" field,
  and keeping the swimlanes one click away.
- **Bias toward legible peaks.** Quiet, correct work must not disappear.
  Folded "done" rows always show their count.
- **Segmentation quality.** Wrong boundaries cost comprehension. Validate
  the rules on real runs; one approach is to have a few users mark
  boundaries on a sample and measure agreement, as the EST studies do.
- **Absence detection.** "Away" from a browser tab is not "away" from the
  fleet. Start with tab visibility plus `last_seen`, and let the user force
  a recap ("catch me up").
- **Narrator privacy.** Final messages can contain secrets despite
  redaction. The narrator should stay off by default and be clearly
  labelled.
- **Measuring success.**
  - Time to answer "what needs me?" after a 3h absence.
  - Accuracy on a short questionnaire about fleet state, a
    situation-awareness probe in the style of Endsley's SAGAT.
  - The number of clicks to reach the evidence for a violation.
  - Narrator accept and edit rates.

---

## Appendix: key sources by area

The links inline above are the primary references. More sources, by area:

- **Cognition and visualization**:
  [Hullman & Diakopoulos 2011](https://dl.acm.org/doi/abs/10.1109/tvcg.2011.255) ·
  [Bach et al., data-comics patterns](https://aviz.saclay.inria.fr/~bbach/datacomics/Bach2018designpatterns.pdf) ·
  [Lee et al. 2015](http://sheelaghcarpendale.ca/innovis/uploads/Publications/Publications/More_Than_Telling_a_Story2015.pdf) ·
  [Kosara & Mackinlay 2013](https://eagereyes.org/publications/Kosara-Computer-2013) ·
  [Guo et al., event-sequence survey](https://arxiv.org/html/2006.14291v1) ·
  [Iqbal & Horvitz 2007](https://dl.acm.org/doi/10.1145/1240624.1240730) ·
  [Martschat & Markert 2018, timeline summarization](https://aclanthology.org/K18-1023/) ·
  [FaithBench](https://arxiv.org/pdf/2410.13210) ·
  [LLM4Log review](https://arxiv.org/html/2604.16359v3) ·
  [Choudhry et al. 2020](https://arxiv.org/abs/2009.02649)
- **Feeds, messaging and news**:
  [Instagram "caught up"](https://about.instagram.com/blog/announcements/introducing-youre-all-caught-up-in-feed) ·
  [Community Notes ranking](https://communitynotes.x.com/guide/en/under-the-hood/ranking-notes) ·
  [Bluesky feed generators](https://docs.bsky.app/docs/starter-templates/custom-feeds) ·
  [LinkedIn Concourse](https://engineering.linkedin.com/blog/2018/05/concourse--generating-personalized-content-notifications-in-near) ·
  [GitHub inbox](https://docs.github.com/en/subscriptions-and-notifications/how-tos/viewing-and-triaging-notifications/managing-notifications-from-your-inbox) ·
  [Slack AI](https://slack.com/blog/news/slack-ai-has-arrived) ·
  [Teams recap](https://techcommunity.microsoft.com/blog/microsoftteamsblog/intelligent-meeting-recap-in-teams-premium-now-available/3832541) ·
  [Gmail summary cards](https://www.androidcentral.com/apps-software/gmail-will-now-automatically-turn-your-long-emails-into-quick-reads-using-gemini) ·
  [BBC AI-news study](https://pressgazette.co.uk/platforms/ai-chatbots-news-bbc/) ·
  [Google News clusters](https://news.googleblog.com/2008/05/keeping-good-news-stories-together-just.html) ·
  [Techmeme](https://news.techmeme.com/081203/automated) ·
  [Ground News rating](https://ground.news/rating-system) ·
  [Semaform](https://www.semafor.com/article/10/18/2022/what-is-a-semaform-anyway-and-why-should-you-care) ·
  [Vox card stacks](https://digiday.com/media/two-years-vox-com-reconsiders-card-stacks/) ·
  [Guardian live blogs](https://www.niemanlab.org/2014/09/the-guardian-has-a-new-format-for-liveblogs-to-make-them-more-readable/) ·
  [Wikipedia Current events](https://en.wikipedia.org/wiki/Wikipedia:Current_events)
- **Ops and agent tools**:
  [Devin session tools](https://docs.devin.ai/work-with-devin/devin-session-tools) ·
  [Copilot agent logs](https://docs.github.com/en/copilot/using-github-copilot/coding-agent/using-the-copilot-coding-agent-logs) ·
  [Jules](https://jules.google/docs/code/) ·
  [Langfuse sessions](https://langfuse.com/docs/observability/features/sessions) ·
  [AgentOps](https://docs.agentops.ai/v2/introduction) ·
  [Laminar traces](https://laminar.sh/docs/platform/viewing-traces) ·
  [Braintrust Topics](https://www.braintrust.dev/docs/observe/topics) ·
  [Anthropic Clio](https://www.anthropic.com/research/clio) ·
  [incident.io timeline](https://docs.incident.io/post-incident/timeline) ·
  [Rootly catch-up](https://docs.rootly.com/ai/incident-catchup) ·
  [PagerDuty AI](https://docs.pagerduty.com/ai-automation/advance) ·
  [Jeli Narrative Builder](https://docs.pagerduty.com/incident-management/after-incident/jeli-post-incident-reviews/post-incident-review-report/narrative-builder) ·
  [Datadog Watchdog](https://www.datadoghq.com/blog/watchdog/) ·
  [Bits AI SRE](https://www.datadoghq.com/blog/building-bits-ai-sre/) ·
  [Honeycomb BubbleUp](https://docs.honeycomb.io/working-with-your-data/bubbleup/) ·
  [BigPanda correlation](https://docs.bigpanda.io/en/alert-correlation-logic) ·
  [Linear Pulse](https://linear.app/docs/pulse) ·
  [Buildkite build page](https://buildkite.com/docs/pipelines/build-page) ·
  [Airflow UI](https://airflow.apache.org/docs/apache-airflow/stable/ui.html)
- **Games, media and operations**:
  [Authoring for story sifters](https://mkremins.github.io/publications/AuthoringSifters_TAP.pdf) ·
  [Kybartas et al.](https://arxiv.org/pdf/2004.10808) ·
  [Stellaris DD #245, Situations](https://forum.paradoxplaza.com/forum/developer-diary/stellaris-dev-diary-245-we-have-a-situation.1514701/) ·
  [CK3 DD #147](https://devtrackers.gg/crusader-kings/p/818beeed-dev-diary-147-some-words-from-the-game-director) ·
  [ggViz](https://arxiv.org/pdf/2107.06495) ·
  [CVPR 2024 "Previously on"](https://arxiv.org/abs/2405.11487) ·
  [Automated Insights](https://en.wikipedia.org/wiki/Automated_Insights) ·
  [Knight Lab TimelineJS](https://timeline.knightlab.com/) ·
  [ISA-18.2 text](https://ia800809.us.archive.org/12/items/RP120601/18.2.pdf) ·
  [HSE shift handover](https://www.hse.gov.uk/humanfactors/topics/shift-handover.htm) ·
  [NASA ISS handover logs](https://ntrs.nasa.gov/api/citations/20120015222/downloads/20120015222.pdf) ·
  [CJCSM 3150.05F SITREP](https://www.jcs.mil/Portals/36/Documents/Library/Manuals/CJCSM%203150.05F.pdf) ·
  [EASA CS-25.1322](https://www.easa.europa.eu/en/downloads/966/en) ·
  [ATSB AO-2015-107](https://skybrary.aero/sites/default/files/bookshelf/4642.pdf)
- **UI components (no-build fit)**: an inline SVG plus an `<ol>` feed fits
  the current `web.go` style. [vis-timeline](https://visjs.github.io/vis-timeline/docs/timeline/)
  (standalone UMD; clustering, nested groups, background ranges) is the only
  library worth considering if the hand-rolled lanes become a burden.
  [TimelineJS](https://timeline.knightlab.com/docs/json-format.html) suits a
  per-episode "story mode" presentation, not fleet monitoring.
