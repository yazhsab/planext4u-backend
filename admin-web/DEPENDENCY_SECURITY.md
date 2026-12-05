# Administrator dependency review

Reviewed 2026-11-04 using the CI Node 24.15.0 runtime. The original npm audit reported 23 findings, including 8 high severity findings. The patched, supported lockfile reports no high or critical findings and three moderate findings from one development dependency chain, described below. The full audit remains visible; no advisory has been suppressed.

## Applied updates

| Dependency | Locked version | Validation |
| --- | --- | --- |
| Zod | 4.6.7 | Existing schema/client and UI tests |
| Vite | 8.3.5 | Production build and browser workflows |
| Vitest / coverage-v8 | 4.1.12 | Existing coverage suite |
| brace-expansion | 2.1.7 and 5.0.12 | Supported patched versions for both API generations |
| js-yaml | 4.3.2 | Supported Redocly 1.34.23 patch |
| source-map-js | 1.2.2 | Source-map production build |
| undici | 7.30.1 | Existing jsdom suite |
| minimatch used by ESLint and TypeScript ESLint | 11.0.1 | Named `minimatch` and `Minimatch` exports remain supported; full lint/typecheck passes |

The only override selects minimatch 10.x consumers and resolves them to the patched 11.0.1 API. It does not replace legacy function-style consumers. The supported Redocly patch removes the affected fast-uri dependency; no direct dependency or incompatible major override was added to mask that advisory.

Primary publisher advisories reviewed include [Vitest mock registration](https://github.com/vitest-dev/vitest/security/advisories/GHSA-qxg6-89mg-rqv8), [Vite filesystem allowlist](https://github.com/vitejs/vite/security/advisories/GHSA-rq7h-c2jc-7f22), [brace expansion complexity](https://github.com/juliangruber/brace-expansion/security/advisories/GHSA-q2hr-2g5m-vwhr), [YAML merge complexity](https://github.com/nodeca/js-yaml/security/advisories/GHSA-2883-xcg3-v3hh), [fast-uri scheme decoding](https://github.com/fastify/fast-uri/security/advisories/GHSA-w74x-v6f9-j3xg), and [Undici TLS options](https://github.com/nodejs/undici/security/advisories/GHSA-2m5v-pch6-74hx).

## Remaining development audit finding

`openapi-typescript@7.13.0` requires Redocly 1.x. Its latest supported patch, `@redocly/openapi-core@1.34.23`, retains the function-style `minimatch@5.1.9` dependency. npm marks this version and its two parents as moderate under [GHSA-g3hv-75wg-m249](https://github.com/isaacs/minimatch/security/advisories/GHSA-g3hv-75wg-m249).

The publisher describes the vulnerable code in version 10.2.6: `firstPhasePreProcess()` with `optimizationLevel >= 2` amplifies path patterns. Inspection of the installed 5.1.9 source confirms that neither that function nor that option exists. This is evidence that the registry's `<11.0.1` affected range is overbroad for this chain; it is an assessment, not a withdrawn advisory or a claim that npm reports zero findings. The dependency is used only to generate types from the repository's trusted admin OpenAPI document and is absent from the production browser bundle.

A blanket minimatch 11 override would break Redocly's function-style API. A Redocly 2 override was rejected because openapi-typescript relies on private 1.x export paths and configuration APIs. Retain the supported 1.x patch until the generator supports a patched dependency path or upstream corrects the advisory range. Revisit this finding when updating the generator.

## Verification

Run `npm ci`, `npm run verify`, `npm run test:e2e` and `npm audit --json` with the pinned CI Node runtime. Verification includes the generated API types, lint, 52 tests with coverage and a production build. The generated admin API file remains byte-identical after the dependency changes. `npm audit --audit-level=high` enforces the high-severity gate while retaining the moderate report described above.
