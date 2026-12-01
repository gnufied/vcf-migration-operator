# CSI migration phase plans

Use [01: Planning Phase](01-planning-phase.md) as a worked example. Start each
plan with its scope, current status, and link to the authoritative design.
Use the body to describe what the operator does today. Distinguish design
requirements from implemented behavior and link to relevant code or tests.
End the document with **one implementation checklist**, grouped by area of
change. Link each group to its design section and put tests beside the
behavior they verify. For example:

```markdown
## Implementation checklist

### Planning APIs (§5)

- [x] Expose volume identities and blockers in SWM status.

### State transitions (§1)

- [ ] Require successful `Planning` before a storage-enabled start.
- [ ] Test that starting directly in `Running` reports `PlanningRequired`
  and leaves `startTime` unset.
```

Use `[x]` for outcomes verified in code or tests and `[ ]` for remaining work.
Track each task once. Use separate items when the code can land before its
test, or when part of a feature already works. If another phase owns the work,
link to that phase in the prose.

When implementing an item, verify the outcome, check the box, and update the
corresponding behavior description and evidence in the same change. To find open work
across the phase plans, run `rg '^- \[ \]' docs/csi-migration-plan/[0-9]*.md`.
