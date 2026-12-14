# Docker

You need Docker with **Compose 2.24.0 or newer** (2.27.2 or newer is recommended). Check with:

```bash
docker compose version
```

If it's missing or older, install it:

- **Mac or Windows:** [Docker Desktop](https://docs.docker.com/desktop/), which includes Compose.
- **Linux:** [Docker Engine](https://docs.docker.com/engine/install/) with the Compose plugin. The
  sections below install both on Debian and Ubuntu, on CentOS Stream, Rocky and AlmaLinux, and on
  Amazon Linux 2023.

## Debian and Ubuntu install

This installs Docker, the Compose plugin and git. It picks Docker's repository for your system
(`debian` or `ubuntu`) from `/etc/os-release`. On a derivative such as Linux Mint, replace
`$ID` with `ubuntu` or `debian`, whichever it's based on. For other systems, see
[Docker's instructions](https://docs.docker.com/engine/install/).

```bash
sudo apt-get update && sudo apt-get install -y ca-certificates curl gnupg git
sudo install -m 0755 -d /etc/apt/keyrings
. /etc/os-release
curl -fsSL "https://download.docker.com/linux/$ID/gpg" | sudo gpg --dearmor -o /etc/apt/keyrings/docker.gpg
echo "deb [arch=$(dpkg --print-architecture) signed-by=/etc/apt/keyrings/docker.gpg] https://download.docker.com/linux/$ID $VERSION_CODENAME stable" \
  | sudo tee /etc/apt/sources.list.d/docker.list > /dev/null
sudo apt-get update && sudo apt-get install -y docker-ce docker-ce-cli containerd.io docker-compose-plugin
sudo usermod -aG docker $USER     # then log out and back in
```

## CentOS Stream, Rocky and AlmaLinux install

This installs Docker, the Compose plugin and git from Docker's repository for CentOS, which these
systems share (tested on versions 9 and 10).

```bash
sudo dnf -y install dnf-plugins-core git
sudo dnf config-manager --add-repo https://download.docker.com/linux/centos/docker-ce.repo
sudo dnf -y install docker-ce docker-ce-cli containerd.io docker-compose-plugin
sudo systemctl enable --now docker
sudo usermod -aG docker $USER     # then log out and back in
```

## Amazon Linux 2023 install

Amazon packages Docker itself, but without the Compose plugin, so that comes from Compose's own
releases.

```bash
sudo dnf -y install docker git
sudo systemctl enable --now docker
sudo mkdir -p /usr/local/lib/docker/cli-plugins
sudo curl -fsSL "https://github.com/docker/compose/releases/latest/download/docker-compose-linux-$(uname -m)" \
  -o /usr/local/lib/docker/cli-plugins/docker-compose
sudo chmod +x /usr/local/lib/docker/cli-plugins/docker-compose
sudo usermod -aG docker $USER     # then log out and back in
```

Run this once. Later, *`dnf upgrade` updates Docker but not the Compose plugin*: to move to a newer
Compose, run the `sudo curl …` command again.

## Running without sudo

Adding `$USER` to the `docker` group (the last line of each install above) lets your account run `docker compose` and `sbd`
without `sudo`. Be aware that this group is as powerful as root on that machine
([details](https://docs.docker.com/engine/install/linux-postinstall/#manage-docker-as-a-non-root-user)).

Deleting, seeding and upgrading data all run in containers, so they don't need `sudo` either.
