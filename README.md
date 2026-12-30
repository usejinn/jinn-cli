<p align="center"><img src="assets/run.gif" alt="jinn run answering a support ticket: the agent's tool calls, then the result folder" width="820"></p>

# jinn

CLI for [Jinn](https://usejinn.com): Linux sandboxes backed by KVM-isolated VMs on your own hardware or Jinn's cloud.

- **BYO pools & hosts:** turn Linux x86_64 machines with `/dev/kvm` into private VM hosts with zero-knowledge storage (local disk, NAS, or your own S3 bucket) or managed storage with optional cloud spillover.
- **Persistent SSH machines:** wake-on-SSH VMs (`<slug>.ssh.usejinn.com`) with end-to-end encrypted ProxyJump SSH, port tunnels (`jinn tunnel`), direct files (`jinn files` / `jinn cp`), browser terminals, and idle disk save.
- **Functions & runs:** versioned JSON definitions with an optional AI agent and checked output manifests, or command-driven sandboxes (`jinn exec`, `jinn cp`, `jinn finish`).

## Install

```sh
curl -fsSL https://github.com/usejinn/jinn-cli/releases/latest/download/install.sh | sh
```

Update in place with `jinn update`. Or with Go 1.25+: `go install usejinn.com/jinn@latest`. Builds for Linux, macOS, and Windows are on the [releases page](https://github.com/usejinn/jinn-cli/releases).

## Bring your own Linux host

Your first host is free ($5/host/month past that, 25 GB/host-month encrypted relay included, $0 compute on your own hardware):

```sh
jinn login                                   # approve this machine in the console
jinn pool create home --storage zero-knowledge
jinn host create --pool home --name my-box   # prints one-line install-host.sh command
# or enroll the current Linux x86_64 box directly:
sudo -E jinn host join --pool home --name my-box
jinn pool show home
```

## Persistent SSH machines & tunnels

Every interactive SSH, terminal, file transfer, and tunnel session is end-to-end encrypted straight to the VM through Jinn's blind relay (`ssh.usejinn.com`):

```sh
jinn ssh-key init                            # generates ~/.ssh/id_ed25519 if missing, uploads .pub, configures ProxyJump
jinn machine create dev --pool home --size m --idle 10
jinn ssh dev                                 # wakes automatically; standard ssh <slug>.ssh.usejinn.com also works
jinn tunnel dev 3000 8080:8000               # E2E encrypted loopback port forwarding
jinn cp ./local.env dev:/workspace/.env      # E2E direct file transfer
jinn shell dev                               # E2E terminal without local SSH keys
```

Works with OpenSSH, VS Code Remote-SSH, Antigravity Remote SSH, `scp`, and `sftp`. See [docs.usejinn.com/machines](https://docs.usejinn.com/machines).

## Functions & agent runs

```sh
echo "$OPENAI_API_KEY" | jinn provider openai --vendor openai --model gpt-5.2
jinn publish function.json
jinn run support-triage --prompt "Ticket #4812: charged twice" --in ./in --out ./result
```

A function declares required outputs in `output_manifest`. A run cannot finish as `succeeded` until those files exist and fit their size limits.

<img src="assets/check.gif" alt="jinn finish refused because report.md is missing, then accepted once it exists" width="820">

Without an `agent` block, `jinn run` boots a clean VM and waits for commands:

<img src="assets/machine.gif" alt="jinn run of a function without an agent, jinn cp and jinn exec into it, jinn finish saving an image, and a run from that image" width="820">

## Commands

| Command | Does |
|---|---|
| `jinn pools`, `jinn pool create\|show\|update\|rm` | Manage BYO host pools (`zero_knowledge` or `managed` storage, spillover) |
| `jinn hosts [--pool NAME]`, `jinn host create\|join\|drain\|undrain\|rm` | Register, install, drain, or revoke BYO Linux hosts |
| `jinn machines`, `jinn machine create\|show\|start\|stop\|heartbeat\|update\|snapshot\|rm` | Manage persistent SSH machines, activity leases, env, secrets, and setup |
| `jinn ssh TARGET [--user USER] [-- SSH_ARGS…]` | Connect via E2E ProxyJump SSH (waking a stopped machine automatically) |
| `jinn ssh-keys`, `jinn ssh-key init\|add\|rm` | Manage account SSH keys and `~/.ssh/config` |
| `jinn tunnel [--bind HOST] [--user USER] TARGET PORT [LOCAL:REMOTE…]` | Forward VM loopback TCP ports locally over an E2E encrypted pipe |
| `jinn files [ls\|cat\|get\|put] TARGET`, `jinn cp LOCAL TARGET:PATH \| TARGET:PATH LOCAL` | Browse, read, upload, and download files over an E2E encrypted pipe |
| `jinn shell [--user USER] TARGET` | Open an E2E encrypted interactive terminal |
| `jinn publish FILE`, `jinn function show\|rm FUNCTION` | Publish, inspect, or delete a function |
| `jinn run FUNCTION [--pool POOL] [--prompt TEXT] [--in DIR] [--out DIR] [--image IMG] [--env K=V] [--secret K[=V]]` | Start a run, follow logs, and download output |
| `jinn exec TARGET -- COMMAND`, `jinn commands TARGET`, `jinn command show\|cancel TARGET CMD` | Run, list, inspect, or cancel commands on a run or running machine |
| `jinn finish RUN [--failed REASON]`, `jinn runs`, `jinn show TARGET`, `jinn logs TARGET --follow` | Finish runs, list history, and stream logs |
| `jinn images`, `jinn image show\|rm IMG\|BASE`, `jinn tools`, `jinn webhook-key` | Manage disk images, inspect agent tool schemas, read webhook public key |
| `jinn providers`, `jinn models VENDOR`, `jinn provider NAME`, `jinn provider rm PROVIDER` | Manage model vendor keys (read from stdin) |
| `jinn login`, `jinn update`, `jinn version` | Authenticate, self-update with Ed25519 signature verification, check version |

Pass `--json` on any command for machine-readable output (single JSON document or JSON lines). Exit codes: `0` ok, `1` run failed, `2` usage error, `3` API error, `4` local/network error (`jinn exec` exits with the remote command's code, or `125` on Jinn error). See [docs.usejinn.com/agents](https://docs.usejinn.com/agents).

Full reference: [docs.usejinn.com/cli](https://docs.usejinn.com/cli). Sign up at [app.usejinn.com](https://app.usejinn.com).

## Verify releases

Releases are built only by [this repository's release workflow](.github/workflows/release.yml) with GitHub provenance attestations, Ed25519 signatures (`SHA256SUMS.sig` checked by `jinn update` against embedded [`release-key.pem`](release-key.pem)), and reproducible builds:

```sh
gh attestation verify jinn-linux-amd64 --repo usejinn/jinn-cli
```

---

Built on the [Go SDK](https://github.com/usejinn/jinn-go). MIT licence. Published from Jinn's main source; open issues here.
