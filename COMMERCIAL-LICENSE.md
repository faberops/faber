# FaberOps Commercial License

`faber` uses a dual-licensing model that keeps the public Go SDK permissively licensed while protecting the operator platform under strong network copyleft or a commercial agreement.

## License Matrix

| Component | Paths | License |
| --- | --- | --- |
| Operator, Controller, CLI, Helm Chart, Web GUI, CRDs, GitOps Integrations, Evals | Root repository, `cmd/`, `api/`, `charts/`, `config/`, `deploy/`, `internal/operator/`, `internal/ui/`, `internal/cli/`, `internal/eval/` | Dual-licensed: [GNU AGPL v3.0 or later](LICENSE) (`AGPL-3.0-or-later`) OR FaberOps Commercial License |
| Public Go Agent SDK | `pkg/engine/` and its transitive internal packages (`internal/engine/`, `internal/observability/`, `internal/store/`) | [Apache License 2.0](pkg/engine/LICENSE) (`Apache-2.0`) |

The `pkg/engine` Apache-2.0 boundary is enforced mechanically in CI by `TestApacheSDKLicenseBoundary` in `pkg/engine/boundary_test.go`.

## Open Source Use (GNU AGPL v3.0)

You may use, modify, and deploy the `faber` operator, Web GUI, CLI, and Helm chart under the terms of the [GNU Affero General Public License v3.0](LICENSE) (`AGPL-3.0-or-later`). Under AGPL-3.0, if you run a modified version as a network service or distribute derivative works, you must make the complete corresponding source code available under AGPL-3.0.

You may embed the `pkg/engine` Go SDK in proprietary or open-source Go applications under the permissive [Apache License 2.0](pkg/engine/LICENSE) without AGPL-3.0 obligations.

## Enterprise Commercial License

Organizations that want to deploy or integrate the `faber` operator without GNU AGPL v3.0 copyleft requirements can purchase a FaberOps Commercial License.

Commercial License benefits include:

- **AGPL-3.0 Exemption**: Run modified builds, embed the operator into proprietary platforms, or offer managed services without AGPL-3.0 source-disclosure obligations.
- **White-Label and Attribution-Off Defaults**: Ship clean internal or customer-facing Git workflows with PR and commit attribution disabled by default (`--attribution=false` or per-repository `spec.attribution.enabled: false`) and custom branding options.
- **Enterprise Support and SLA**: Dedicated engineering support, priority security patches, and response-time SLAs for production Kubernetes fleets.
- **Custom Forge and Policy Guidance**: Architecture review for multi-cluster PostgreSQL HA, OIDC/RBAC governance, and air-gapped validator images.

## Contact

To request commercial licensing terms, enterprise pricing, or a custom SLA, contact [sales@faberops.dev](mailto:sales@faberops.dev).
