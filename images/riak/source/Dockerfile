# Builds the Riak RPM from upstream source, for releases files.tiot.jp has no usable package for.
# The result is what upstream's own `make package` produces; ../Dockerfile installs it like the
# downloaded RPMs. Exported to ../packages by ../build.sh:
#
#   docker buildx build --output type=local,dest=images/riak/packages images/riak/source
#
# Nothing here targets the build host's CPU (-march), so the arm64 package runs on any ARMv8,
# unlike upstream's graviton3 builds.
ARG RHEL_VERSION=9

# AlmaLinux is binary compatible with the UBI base the RPM is installed on; UBI's own repositories lack
# pam-devel, which riak_auth_mods needs.
FROM docker.io/library/almalinux:${RHEL_VERSION} AS otp
# The newest OTP Riak 3.4 supports. OTP 26 itself is out of upstream support, see docs/security.md.
ARG OTP_VERSION=26.2.5.21
ARG OTP_SHA256=e1fde86f4e2874d4c136221a34753b5b785d762b910fb3fb35a23a6a7faf0a64
RUN dnf install -y gcc gcc-c++ make perl tar gzip findutils ncurses-devel openssl-devel \
    && dnf clean all
RUN curl -fsSLo /tmp/otp.tar.gz \
        "https://github.com/erlang/otp/releases/download/OTP-${OTP_VERSION}/otp_src_${OTP_VERSION}.tar.gz" \
    && echo "${OTP_SHA256}  /tmp/otp.tar.gz" | sha256sum -c - \
    && mkdir /tmp/otp && tar xzf /tmp/otp.tar.gz -C /tmp/otp --strip-components=1 && rm /tmp/otp.tar.gz \
    && cd /tmp/otp \
    && ./configure --prefix=/usr/local --without-javac --without-odbc \
    && make -j"$(nproc)" && make install \
    && cd / && rm -rf /tmp/otp

FROM otp AS build
ARG RIAK_VERSION=3.4.2
ARG RIAK_COMMIT=13a5daab206351d197116769ab06aa603198833e
RUN dnf install -y git cmake autoconf automake libtool diffutils which pam-devel rpm-build systemd \
    && dnf clean all
COPY pins.txt pin-sources.sh /tmp/
RUN /tmp/pin-sources.sh /tmp/pins.txt
RUN git clone --quiet --depth 1 --branch "riak-${RIAK_VERSION}" https://github.com/OpenRiak/riak /src/riak \
    && [ "$(git -C /src/riak rev-parse HEAD)" = "${RIAK_COMMIT}" ]
WORKDIR /src/riak
# patches/<dependency>/*.patch: fixes upstream has not released yet, each with its reason on top.
# `make package` compiles and packages the dependencies fetched here.
COPY patches/ /src/patches/
RUN ./rebar3 get-deps \
    && for p in /src/patches/*/*.patch; do \
        dep="$(basename "$(dirname "$p")")"; \
        git -C "_build/default/lib/$dep" apply --verbose "$p" || exit 1; \
    done
RUN make package
# The packaged code is the patched code: rebar3 has not fetched a dependency anew.
RUN for p in /src/patches/*/*.patch; do \
        git -C "_build/default/lib/$(basename "$(dirname "$p")")" apply --check --reverse "$p" || exit 1; \
    done
# Every git checkout that went into the build, to spot an input that is not pinned.
RUN find _build -name .git -prune | sort | while read -r d; do \
        printf '%s %s%s\n' "$(git -C "${d%/.git}" rev-parse HEAD)" "${d%/.git}" \
            "$(git -C "${d%/.git}" diff --quiet || echo ' (patched)')"; done | tee /src/sources.txt \
    && mkdir /out && cp rel/pkg/out/packages/riak-*."$(uname -m)".rpm /out/ && cp /src/sources.txt "/out/sources-$(uname -m).txt" \
    && ls -l /out

FROM scratch
COPY --from=build /out/ /
