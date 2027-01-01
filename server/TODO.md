# TODO — Share checkout identity between the CLI and server

For the same checkout and Compose inputs, our CLI and `compose serve` should
resolve the same project name and apply the same checkout label. Keep upstream
merges straightforward by isolating Xe code in new files and using small,
localized hooks in upstream files.

## Implementation

- [ ] Extract checkout discovery, ID creation, workspace and local-origin
      detection, interpolation variables, and container labeling from
      `server/project_identity.go` into `internal/xe/identity.go`. Keep the
      serve-root boundary and server diagnostics in `server/`.
- [ ] Add `cmd/compose/xe.go`. Resolve the checkout from the effective project
      directory, accounting for `-f`, `--project-directory`, and parent-directory
      discovery. Supply `XE_PROJECT_ID` and `XE_PROJECT_SUFFIX` before interpolation
      in both `ToProject` and `ToModel`. Use existing project option hooks where
      possible. Preserve explicit `-p` and `COMPOSE_PROJECT_NAME` precedence.
- [ ] Apply `dev.xe.project-id` consistently when creating containers. Share
      ownership checks for checkout-scoped mutations in a separate change.
      Keep watch coordination and in-memory locks in the server. The CLI must
      continue to work without a running server.

## Verification

- [ ] Compare CLI `config`, CLI `up`, and server results for a main checkout,
      a linked workspace, a clone with a local origin, and a directory outside
      JJ. Test both CLI-first and server-first ID creation.
- [ ] Update naming examples and conflict hints. Document how existing
      `-local` stacks are affected and what stock Docker Compose does when
      the Xe variables are unset.
- [ ] Review the upstream diff. Preserve upstream interfaces, function
      signatures, and lifecycle orchestration. Leave upstream's separate
      project option builders intact.
