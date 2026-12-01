# Margo

Margo has notes.

[简体中文](docs/README.zh-CN.md)

Margo is a local-first code review agent for diffs. It reviews uncommitted changes or a committed range with read-only repository tools, verifies candidate findings with a second agent pass, and writes local terminal, JSON, or Markdown output.

Status: early development. Phase 1 supports local review only; it does not create or post GitHub reviews.

## Install

```sh
go install github.com/klarkxy/margo/cmd/margo@latest
```

Margo requires `git` on `PATH`.

## Use

Review uncommitted changes in the current repository:

```sh
margo review
```

Review a committed range at its merge base:

```sh
margo review --base <revision> [--head <revision>]
```

Choose output and execution options:

```sh
margo review --json
margo review --md
margo review -v --model klarkxy/deepseek-v4.1-flash --effort low --verify independent
```

`--verify` accepts `independent` (the default) or `fork`. With no command, `margo` behaves like `margo review`.

List tool-capable models visible through the local model provider:

```sh
margo models
```

Check which streaming protocol works for a model:

```sh
margo doctor [model]
```

## Model setup

Margo first looks for a local magpie gateway on `127.0.0.1` (default port `3425`, or the read-only `port` value in magpie's settings). When detected, it uses the gateway key `magpie-margo` and can list gateway models with `margo models`.

You can instead configure providers in `os.UserConfigDir()/margo/config.json`; API keys are read only from the environment variables named by `api_key_env`. The binary itself never stores plaintext keys.

If no doctor result exists for a model, Margo runs the protocol checks automatically before starting a review.

## License

Margo is distributed under the Star And Thank Author License (SATA) 2.1. See [LICENSE.txt](LICENSE.txt).
