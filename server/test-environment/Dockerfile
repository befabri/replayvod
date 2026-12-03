FROM golang:1.26.11-alpine3.23@sha256:23f198931d4bd83b4f5a613bd75656257ae8bf832dcbc2db80e1050b5219ca2a
RUN apk add --no-cache build-base git docker-cli
ENV GOTOOLCHAIN=local GOPATH=/workspace/.offtest-home/go
