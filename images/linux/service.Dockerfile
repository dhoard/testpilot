# The Linux image of another service's runner, for backends/docker.sh and
# podman.sh. SERVICE is gitlab, forgejo or bitbucket. It runs the same
# images/guest/setup-SERVICE.sh as a virtual machine's image, and starts
# start-SERVICE, which reads the key from TESTPILOT_KEY. Build it from the
# top of the repository.
#
#   docker build --build-arg SERVICE=gitlab -t testpilot/runner-gitlab -f images/linux/service.Dockerfile images
FROM ubuntu:24.04
ARG SERVICE

# Git writes files much faster with a worker for each core.
RUN test -n "$SERVICE" || { echo 'give --build-arg SERVICE=gitlab, forgejo or bitbucket' >&2; exit 1; } \
 && apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates curl git jq socat sudo tar unzip zip xz-utils zstd \
 && git config --system checkout.workers 0 \
 && useradd -m -s /bin/bash runner \
 && echo 'runner ALL=(ALL) NOPASSWD:ALL' > /etc/sudoers.d/runner

COPY guest/fetch.sh guest/setup-${SERVICE}.sh /tmp/setup/
COPY guest/start-${SERVICE} /usr/local/bin/
RUN ln -s "start-$SERVICE" /usr/local/bin/start-service
# socat serves the cache of CACHE, as backends/docker.sh asks of the image.
LABEL testpilot.cache=socket

USER runner
WORKDIR /home/runner
RUN bash "/tmp/setup/setup-$SERVICE.sh" \
 && sudo rm -rf /tmp/setup /var/lib/apt/lists/*
ENTRYPOINT ["/usr/local/bin/start-service"]
