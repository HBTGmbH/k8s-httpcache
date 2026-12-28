FROM varnish:9.1.1-1@sha256:bf2054a9f77fd233eaefc8023523ab95fc80abbacc5040eafcc6f0cee4ba72ca
ARG BINARY=k8s-httpcache
COPY --chmod=755 ${BINARY} /usr/local/bin/k8s-httpcache
ENTRYPOINT ["/usr/local/bin/k8s-httpcache"]
CMD []
