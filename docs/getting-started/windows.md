# Installing on Windows

Incus runs on Linux. On Windows you use the `incus` client and `incus-compose`
with an Incus server on another machine, over HTTPS. You need neither Docker nor
WSL.

```mermaid
flowchart LR
    subgraph W["Windows 10 / 11"]
        BIN["on your PATH:<br/>incus.exe<br/>incus-compose.exe"]
    end

    subgraph S["a Linux Incus server"]
        INCUSD["incusd<br/>core.https_address set"]
        INCUSD --> INST["your instances"]
    end

    BIN -->|"HTTPS, client certificate"| INCUSD
    BIN -.->|"not available from here: builds,<br/>and bind mounts unless seeded"| INST
```

_Since: v1.0.0_. macOS works the same way, but is not tested as much.

## Prerequisites

- Windows 10 or 11, `x86_64` or `arm64`
- An Incus server that
  [listens on the network](index.md#incus-must-listen-on-the-network-required),
  and someone who can create a trust token on it

## 1. Create a directory for the programs

Create `%LOCALAPPDATA%\bin` and add it to your user `PATH`: Settings -> "Edit
environment variables for your account" -> `Path` -> New. Then open a **new**
terminal.

![environment.png](../assets/6qk9CMLDg/environment.png)

## 2. Install the incus client

Download `bin.windows.incus.x86_64.exe` or `bin.windows.incus.arm64.exe` from
the Incus [Releases](https://github.com/lxc/incus/releases) into that directory
and rename it to `incus.exe`.

## 3. Install incus-compose

Download the `windows` archive for `amd64` or `arm64` from the incus-compose
[Releases](https://github.com/lxc/incus-compose/releases), and copy
`incus-compose.exe` from it into the same directory.

![binaries.png](../assets/6qk9CMLDg/binaries.png)

Check both:

```powershell
incus version
incus-compose version
```

## 4. Connect to the server

On the server, create a token:

```bash
incus config trust add <clientname>
```

On Windows, use it to add the server, and make it the default:

```powershell
incus remote generate-certificate
incus remote add <servername> <serverip>
incus remote switch <servername>
incus list --all-projects
```

If this fails with a certificate error, check the clock of your PC.

![token-auth.png](../assets/6qk9CMLDg/token-auth.png)

## incus-compose in action

![immich-up.png](../assets/6qk9CMLDg/immich-up.png)
![immich-exec.png](../assets/6qk9CMLDg/immich-exec.png)
![immich-down.png](../assets/6qk9CMLDg/immich-down.png)

## What is different on Windows

- **Bind mounts** are copied to the server with
  [`seed`](../extras.md#volume-seeding), since it cannot see your files. For
  data that stays on the server, use a named volume.
- **Building images** is not available. Build elsewhere and use the image from a
  registry.

Have fun with Incus and incus-compose on Windows!

## See Also

- [Getting Started](index.md)
- [CLI Reference](../cli-reference/index.md)
- [Compose Compatibility](../compose-compatibility/index.md)
