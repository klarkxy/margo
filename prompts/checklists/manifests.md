# Package and dependency manifest review checklist

Focus on supply-chain security, dependency resolution bugs, and packaging hazards:

- **Install-time execution and supply chain**: Scrutinize added or modified install/build hooks (`preinstall`, `postinstall`, `prepare`, custom build scripts), unpinned git/URL/tarball sources or wildcard/floating versions (`*`, `latest`), typosquatted package names, custom registries, and `replace`/`overrides`/`resolutions` pointing to local paths or untrusted forks.
- **Runtime vs build dependency placement**: Check that packages imported at runtime are not placed only in `devDependencies`/test scopes (breaking production installs) and that transitive or peer dependency version bounds do not conflict with existing consumers.
- **Runtime and compatibility constraints**: Verify minimum language/runtime version bumps (`go`, `engines`, `requires-python`, `rust-version`) and major dependency upgrades match actual host/CI targets and do not break public consumers.
- **Credentials and artifact leakage**: Flag tokens or credentials embedded in registry URLs or scripts, disabled TLS/integrity verification, and publish/package file globs that could include `.env`, private keys, or internal test artifacts.
