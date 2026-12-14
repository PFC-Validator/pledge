# The runner allows HTTPS only. Use a Debian CA bundle without an HTTP apt bootstrap.
FROM buildpack-deps:trixie-curl AS certs
FROM debian:trixie-slim
ARG REVISION
ARG VERSION
LABEL org.opencontainers.image.source="https://github.com/PFC-Validator/pledge" \
      org.opencontainers.image.title="Pledge" \
      org.opencontainers.image.description="Pledge chain daemon and CLI" \
      org.opencontainers.image.revision="$REVISION" \
      org.opencontainers.image.version="$VERSION" \
      org.opencontainers.image.licenses="Apache-2.0"
COPY --from=certs /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY . /opt/pledge/
RUN ln -s /opt/pledge/bin/terrad /usr/bin/terrad && \
    ln -s /opt/pledge/bin/pledged /usr/bin/pledged && \
    mkdir -p /home/pledge && chown 65532:65532 /home/pledge
ENV HOME=/home/pledge PATH=/opt/pledge/bin:$PATH
WORKDIR /home/pledge
USER 65532:65532
ENTRYPOINT ["/bin/terrad"]
CMD ["version"]
