# Domain Docs

How the engineering skills should consume this repo's domain documentation when exploring the codebase.

## Before exploring, read these

- [CONTEXT.md](../../CONTEXT.md) is the glossary. Look up the term before naming an issue, type, or test.
- Read the [architecture decisions](../adr/) relevant to the change, and check whether a later decision supersedes them.

If any of these files don't exist, **proceed silently**. Don't flag their absence; don't suggest creating them upfront. The `/domain-modeling` skill creates them lazily when terms or decisions actually get resolved.

## File structure

```
/
├── CONTEXT.md        # glossary
├── docs/
│   ├── adr/          # architecture and protocol decisions
│   ├── prd/          # offline PRDs (only when gh is unavailable)
│   └── issues/       # offline implementation issues (only when gh is unavailable)
└── ...               # Go module: sidecar, adapter types package, conformance suite
```

Each participating site keeps its own adapter layer in its own repository. This repo owns the server-to-server protocol, the adapter contract, and the conformance suite — never a specific site's implementation.

## Use the glossary's vocabulary

When your output names a domain concept (in an issue title, a refactor proposal, a hypothesis, a test name), use the term as defined in `CONTEXT.md`. Don't drift to synonyms the glossary explicitly avoids.

Core terms to keep stable (until `CONTEXT.md` defines them): 边车 (sidecar), 适配接口 (adapter API), 持有方 (owning server), 镜像房间 (mirror room), 影子用户 (shadow user), 一致性测试套件 (conformance suite).

If the concept you need isn't in the glossary yet, that's a signal — either you're inventing language the project doesn't use (reconsider) or there's a real gap (note it for `/domain-modeling`).

## Flag ADR conflicts

If your output contradicts an existing ADR, surface it explicitly rather than silently overriding:

> This would change the room ownership decision: only the owning server may assign sequence numbers. Here is why the decision should be reopened.
