FROM pgvector/pgvector:1.0.0-pg19-trixie AS build

ARG PG_VECTORSEARCH_REF=7d7024342ceb3804df64cd9c5d57dbaf813c874e

RUN apt-get update && apt-get install -y --no-install-recommends \
    build-essential ca-certificates curl libopenblas-dev meson ninja-build \
    pkg-config postgresql-server-dev-19 \
    && rm -rf /var/lib/apt/lists/*

WORKDIR /build/pg_vectorsearch
RUN curl -fsSL "https://github.com/timescale/pg_vectorsearch/archive/${PG_VECTORSEARCH_REF}.tar.gz" \
    | tar xz --strip-components=1 \
    && meson setup builddir --buildtype=release -Dpostgresql=enabled -Dtools=disabled -Dblas=enabled \
    && DESTDIR=/install meson install -C builddir

FROM pgvector/pgvector:1.0.0-pg19-trixie
RUN apt-get update && apt-get install -y --no-install-recommends libopenblas0-pthread \
    && rm -rf /var/lib/apt/lists/*
COPY --from=build /install/usr/lib/postgresql/19/lib/ /usr/lib/postgresql/19/lib/
COPY --from=build /install/usr/share/postgresql/19/extension/ /usr/share/postgresql/19/extension/
