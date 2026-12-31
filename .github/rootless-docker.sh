#!/bin/sh
# Starts a rootless Docker on a GitHub runner, beside the one that is there.
# Sandboxes refuse to run in a Docker that belongs to root.
set -eu
version=$(docker version --format '{{.Client.Version}}')
bin="$RUNNER_TEMP/rootless" run="/run/user/$(id -u)"
mkdir -p "$bin"
curl -fsSL --retry 3 "https://download.docker.com/linux/static/stable/$(uname -m)/docker-rootless-extras-$version.tgz" |
  tar -xz -C "$bin" --strip-components=1

sudo apt-get update -qq
sudo apt-get install -y -qq uidmap slirp4netns > /dev/null
sudo sysctl -q -w kernel.apparmor_restrict_unprivileged_userns=0
grep -q "^$(id -un):" /etc/subuid || sudo usermod --add-subuids 200000-265535 --add-subgids 200000-265535 "$(id -un)"

# The limits of sandboxes need these controllers.
sudo mkdir -p /etc/systemd/system/user@.service.d
printf '[Service]\nDelegate=cpu cpuset io memory pids\n' | sudo tee /etc/systemd/system/user@.service.d/delegate.conf > /dev/null
sudo systemctl daemon-reload
sudo loginctl enable-linger "$(id -un)"
sudo systemctl restart "user@$(id -u).service"

export XDG_RUNTIME_DIR="$run" DBUS_SESSION_BUS_ADDRESS="unix:path=$run/bus"
systemd-run --user --quiet --unit=rootless-docker -p Delegate=yes --setenv=PATH="$bin:$PATH" "$bin/dockerd-rootless.sh"
address="unix://$run/docker.sock"
for _ in $(seq 60); do
  if docker -H "$address" info > /dev/null 2>&1; then
    docker -H "$address" info --format 'Docker {{.ServerVersion}}, {{.CgroupDriver}} cgroups, {{.SecurityOptions}}'
    echo "SPECTER_TEST_CONTAINERS=$address" >> "$GITHUB_ENV"
    echo "DOCKER_HOST=$address" >> "$GITHUB_ENV"
    exit 0
  fi
  sleep 1
done
journalctl --user -u rootless-docker --no-pager | tail -50
exit 1
