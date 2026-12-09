FROM postgres:19-trixie

ARG TARGETARCH
ARG VCHORD_VERSION=1.5.0

RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates curl \
    && package="postgresql-19-vchord_${VCHORD_VERSION}-1_${TARGETARCH}.deb" \
    && url="https://github.com/pgsty/vchord/releases/download/${VCHORD_VERSION}/${package}" \
    && cd /tmp \
    && curl -fsSLO "$url" \
    && curl -fsSLO "$url.sha256" \
    && sha256sum -c "$package.sha256" \
    && apt-get install -y --no-install-recommends "./$package" \
    && rm "$package" "$package.sha256" \
    && apt-get purge -y --auto-remove curl \
    && rm -rf /var/lib/apt/lists/*
