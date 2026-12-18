# Gives a runner image a Podman of its own, so that a job's image and
# services run inside the job's container, in a pool of backends/podman.sh.
# IMAGE is the runner image to start from. Build it from the top of the
# repository.
#
#   podman build --format docker --build-arg IMAGE=testpilot/runner-gitlab -t testpilot/runner-gitlab-podman -f images/linux/podman.Dockerfile images
ARG IMAGE
FROM ${IMAGE}

# The runner's user gets every other user of the pool's container for its
# own containers, as a job's image may use any up to nogroup, which is
# 65,534. The pool's container has 65,536 users, numbered from 0, so the last
# range ends at 65,535.
USER root
RUN apt-get update \
 && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends podman fuse-overlayfs slirp4netns uidmap netavark aardvark-dns iptables \
 && rm -rf /var/lib/apt/lists/* \
 && u=$(id -u runner) \
 && printf 'runner:1:%s\nrunner:%s:%s\n' "$((u - 1))" "$((u + 1))" "$((65535 - u))" | tee /etc/subuid > /etc/subgid
# An image named without its registry, such as postgres:17, is Docker Hub's,
# as it is for Docker, which GitHub's runner takes this Podman for.
RUN echo 'unqualified-search-registries = ["docker.io"]' > /etc/containers/registries.conf.d/docker.conf
# The start scripts ask this which network the job's own Podman gives its
# containers, so that it is never the host's own.
COPY guest/podman-net /usr/local/bin/testpilot-podman-net
USER runner
# The start script takes this word as GUEST_CMD gives it in a virtual machine.
CMD ["docker"]
