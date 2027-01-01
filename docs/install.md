# Installation

For production deployments, see [Orchestrator deployment](deployment.md). The following text walks you through the manual way of installation and the necessary configuration to make it work.

The following assumes you will be using the same machine for both the `orchestrator` binary and the MySQL backend.
If not, replace `127.0.0.1` with appropriate host name. Replace `orch_backend_password` with your own super secret password.

#### Which package do I need?

Each release publishes three package variants (as `.deb`, `.rpm`, and `.tar.gz`, for both `amd64` and `arm64`):

- **`orchestrator`** — the full server install. Contains the `orchestrator` binary, the web UI resources, sample config files, and the systemd unit. This is what you want on the host(s) that will run the `orchestrator` service with the HTTP API and web interface.
- **`orchestrator-cli`** — the `orchestrator` binary only. Pick this when you want to run `orchestrator` from the command line (CLI mode) or as an HTTP API server without the web UI, and you do not need the sample configs or systemd unit.
- **`orchestrator-client`** — a thin bash wrapper around the HTTP API (see [orchestrator-client](orchestrator-client.md)). It is a single shell script that depends on `jq`; install it on ops/app boxes that need to talk to an already-running `orchestrator` service without shipping the Go binary. Because it is shell-only, the package is only a few KB — that is expected.

If you are unsure, install `orchestrator`.

#### Install with one command

This finds the architecture and the package manager of the machine, downloads the right package of the latest release, checks its SHA-256 checksum and installs it. `jq` is installed too, because the packages depend on it.

```shell
curl -fsSL https://raw.githubusercontent.com/ProxySQL/orchestrator/master/script/install.sh | sudo bash
```

That installs `orchestrator`. Name the package to get another one, and add `-v` for a certain version, from 4.31.1 on:

```shell
curl -fsSL https://raw.githubusercontent.com/ProxySQL/orchestrator/master/script/install.sh | sudo bash -s -- orchestrator-client -v 4.32.1
```

- **In CI or an image, use `-v`.** Without it, the version changes on the day of a release.
- **Run it again to upgrade.** If the version is already there, nothing changes. It goes back to an older version only if you ask for that version with `-v`.
- **It doesn't write a configuration, or start or restart the service.** It prints those steps after installing `orchestrator`.
- **To read it first,** download [install.sh](https://github.com/ProxySQL/orchestrator/blob/master/script/install.sh) and run `sudo bash install.sh -h`.

Exit codes: 0 means installed or already there, 1 failed, and 2 wrong usage or a system that isn't supported.

| System, on `amd64` or `arm64` | `orchestrator` and `orchestrator-cli` | `orchestrator-client` |
|---|---|---|
| Debian, Ubuntu and others with `apt-get`, with glibc 2.34 or newer, such as Debian 12 and Ubuntu 22.04 | yes | yes |
| RHEL, Fedora, Amazon Linux and others with `dnf`, with glibc 2.34 or newer, such as Rocky Linux 9 and Amazon Linux 2023 | yes | yes |
| The same with an older glibc, such as Ubuntu 20.04, Debian 11 and Rocky Linux 8 | no, the released program doesn't start there | yes |
| Any other, such as openSUSE and Alpine | no, see below for the tarball | no |

`getconf GNU_LIBC_VERSION` shows your glibc version. The script stops before it changes anything if the package can't run.

#### Install by hand

Take the files from the [releases page](https://github.com/ProxySQL/orchestrator/releases). `amd64` is called `x86_64` in the name of an `.rpm`, and `arm64` is `aarch64`. The program needs glibc 2.34 or newer here too.

- From `DEB`. Use `apt-get`, not `dpkg -i`, because `apt-get` also installs `jq`:

      sudo apt-get install ./orchestrator_4.32.1_amd64.deb

- From `RPM`:

      sudo dnf install ./orchestrator-4.32.1-1.x86_64.rpm

- From the tarball, which holds the same files as the `orchestrator` package. It needs `jq` too. Keep the two options, so `tar` leaves existing folders as they are:

      sudo tar -xzf orchestrator-4.32.1-linux-amd64.tar.gz -C / --no-same-owner --no-overwrite-dir

The `orchestrator` package installs onto `/usr/local/orchestrator`.

#### Check the signature

The checksum finds a damaged download. To also check who made the release, verify the signature on the list of checksums, in the folder with your package. The key's fingerprint has to be `653F85BB38256DF8A96206C3E8CA2E8D8217C97E`:

```shell
curl -fsSLO https://github.com/ProxySQL/orchestrator/releases/download/v4.32.1/SHA256SUMS
curl -fsSLO https://github.com/ProxySQL/orchestrator/releases/download/v4.32.1/SHA256SUMS.asc
curl -fsSL https://repo.proxysql.com/ProxySQL/proxysql-3.0.x/repo_pub_key | gpg --import
gpg --verify SHA256SUMS.asc SHA256SUMS
sha256sum --check --ignore-missing SHA256SUMS
```

#### Setup backend MySQL server

Setup a MySQL server for backend, and invoke the following:

    CREATE DATABASE IF NOT EXISTS orchestrator;
    CREATE USER 'orchestrator'@'127.0.0.1' IDENTIFIED BY 'orch_backend_password';
    GRANT ALL PRIVILEGES ON `orchestrator`.* TO 'orchestrator'@'127.0.0.1';

`Orchestrator` uses a configuration file, located in either `/etc/orchestrator.conf.json` or relative path to binary `conf/orchestrator.conf.json` or
`orchestrator.conf.json`.

Tip: the installed package includes a file called `orchestrator.conf.json.sample` with some basic settings which you can use as baseline for `orchestrator.conf.json`. It is found in `/usr/local/orchestrator/orchestrator-sample.conf.json` and you may also find `/usr/local/orchestrator/orchestrator-sample-sqlite.conf.json` which has a SQLite-oriented configuration. Those sample files are also available [on the `orchestrator` repository](https://github.com/proxysql/orchestrator/tree/master/conf).

Edit `orchestrator.conf.json` to match the above as follows:

    ...
    "MySQLOrchestratorHost": "127.0.0.1",
    "MySQLOrchestratorPort": 3306,
    "MySQLOrchestratorDatabase": "orchestrator",
    "MySQLOrchestratorUser": "orchestrator",
    "MySQLOrchestratorPassword": "orch_backend_password",
    ...

#### Grant access to orchestrator on all your MySQL servers
For `orchestrator` to detect your replication topologies, it must also have an account on each and every topology. At this stage this has to be the
same account (same user, same password) for all topologies. On each of your masters, issue the following:

    CREATE USER 'orchestrator'@'orch_host' IDENTIFIED BY 'orch_topology_password';
    GRANT SUPER, PROCESS, REPLICATION SLAVE, RELOAD ON *.* TO 'orchestrator'@'orch_host';
    GRANT SELECT ON mysql.slave_master_info TO 'orchestrator'@'orch_host';
    GRANT SELECT ON ndbinfo.processes TO 'orchestrator'@'orch_host'; -- Only for NDB Cluster

> `REPLICATION SLAVE` is required for `SHOW SLAVE HOSTS`, and for scanning binary logs in favor of [Pseudo GTID](#pseudo-gtid)
> `RELOAD` required for `RESET SLAVE` operation
> `PROCESS` required to see replica processes in `SHOW PROCESSLIST`
> On MySQL 5.6 and above, and if using `master_info_repository = 'TABLE'`, let orchestrator have access
> to the `mysql.slave_master_info` table. This will allow orchestrator to grab replication credentials if need be.

Replace `orch_host` with hostname or orchestrator machine (or do your wildcards thing). Choose your password wisely. Edit `orchestrator.conf.json` to match:

    "MySQLTopologyUser": "orchestrator",
    "MySQLTopologyPassword": "orch_topology_password",


Consider moving `conf/orchestrator.conf.json` to `/etc/orchestrator.conf.json` (both locations are valid)

To execute `orchestrator` in command line mode or in HTTP API only, all you need is the `orchestrator` binary.
To enjoy the rich web interface, including topology visualizations and drag-and-drop topology changes, you will need
the `resources` directory and all that is underneath it. If you're unsure, don't touch; things are already in place.
