FROM varnish:6.0.18@sha256:412bf6f34c06301334c194a41a3560c520f8e71604b3cf69bb8db25e8ab232b7
ARG BINARY=k8s-httpcache
COPY --chmod=755 ${BINARY} /usr/local/bin/k8s-httpcache
ENTRYPOINT ["/usr/local/bin/k8s-httpcache"]
CMD []
