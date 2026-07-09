# Anki Deck Audit Design

## Goal

Update `All_Decks__System_Design__General.txt` in place so its DistTaskQueue
material matches the current repository and every retained note follows effective
spaced-repetition formulation. Copy the verified import file to
`~/Downloads/All_Decks__System_Design__General.txt`.

## Sources of truth

Use current implementation and tests as the highest-priority source, followed by
current operational artifacts and project documentation. Use `INTERVIEW-BRIEF.md`
and the existing deck as inventories, not unquestioned authorities. Resolve any
conflict in favor of executable behavior and measured evidence.

Use the supplied SuperMemo twenty-rules article as the formulation standard:
minimum information, one recall target per prompt, context cues, avoidance of
sets and interference, useful redundancy, sources, date stamps for volatile
facts, and prioritization.

## Scope

- Preserve the Anki text-import headers, Basic note type, deck path, tab-separated
  fields, and tags field.
- Audit every existing note for atomicity, prompt clarity, answer length,
  duplication, interference, and import safety.
- Verify every DistTaskQueue claim against the current repository.
- Add missing high-value DistTaskQueue notes covering architecture, data flow,
  invariants, recovery, retry behavior, idempotency, scaling, security,
  operations, testing, limitations, and demonstrated incidents.
- Retain useful non-project interview and distributed-systems notes, improving
  their formulation without attempting to invent evidence for personal claims
  that the repository cannot verify.
- Remove exact duplicates and notes made obsolete by corrected replacements.
- Do not change application code, project behavior, or unrelated files.

## Card formulation

Each prompt will include the shortest context label needed to prevent
interference. Each answer will test one principal fact. Multi-part answers will
be split when their parts can be recalled independently. Explanatory material
will be kept only when it helps reconstruct the reasoning and will follow the
direct answer.

Stable concepts may appear from more than one useful retrieval direction.
Volatile measurements and deployment facts will carry an `as of 2026-07` cue or
tag. Source tags will identify repository evidence without requiring source
paths to be memorized.

## Verification

The final audit will check:

1. Every non-header row has exactly five tab-separated fields.
2. Note type, deck, prompts, answers, and tags are non-empty.
3. Prompts are unique after normalization.
4. No accidental multiline records or malformed quoting remain.
5. DistTaskQueue numbers and behavior match current code, tests, configuration,
   documentation, or checked-in measurement artifacts.
6. Relevant Go tests and any existing deck-validation tooling pass.
7. The workspace file and Downloads export are byte-identical.

## Deliverables

- Updated `All_Decks__System_Design__General.txt` in the repository root.
- Identical export at `~/Downloads/All_Decks__System_Design__General.txt`.
- A concise completion report listing card counts, important factual changes,
  validation results, and any claims left intentionally unchanged because the
  repository cannot verify them.
