## What and why

<!-- What changes and why. Link the issue if there is one. -->

## Checklist

- [ ] Tests cover the behaviour change (`go test -race ./...`)
- [ ] `go generate ./...` leaves no diff (after a change in `api/v1alpha1`)
- [ ] `hack/chart-test.sh` passes (after a chart change; golden files updated on purpose)
- [ ] Documentation is updated in both languages, and `CHANGELOG.md` under "Unreleased"
- [ ] No names, addresses or secrets of a real installation
