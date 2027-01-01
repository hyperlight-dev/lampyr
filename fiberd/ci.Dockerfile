FROM ubuntu:24.04@sha256:541f4bc68ba6724c7bbf055e3f8e9fd1be134f690a5521a22e7904249ed82f09

RUN status=0; \
    apt_flags='-o Acquire::Retries=3 -o Acquire::http::Pipeline-Depth=0 -o Acquire::http::No-Cache=true -o Acquire::http::Timeout=20'; \
    for attempt in 1 2 3; do \
        status=0; \
        DEBIAN_FRONTEND=noninteractive apt-get $apt_flags -o APT::Update::Error-Mode=any update -q \
            && DEBIAN_FRONTEND=noninteractive apt-get $apt_flags install -y --no-install-recommends ca-certificates \
            || status=$?; \
        if [ "$status" -eq 0 ]; then break; fi; \
        rm -rf /var/lib/apt/lists/* /var/cache/apt/archives/partial/*; \
        if [ "$attempt" -lt 3 ]; then sleep $((attempt * 2)); fi; \
    done; \
    rm -rf /var/lib/apt/lists/* && exit "$status"

COPY build/serving-controller /usr/local/bin/serving-controller

ENTRYPOINT ["/usr/local/bin/serving-controller"]
