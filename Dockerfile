FROM golang:1.25-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -o /out/mongo-adapter .

FROM alpine:3.23
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /out/mongo-adapter /usr/local/bin/mongo-adapter
RUN mkdir -p /var/lib/mongo-adapter && chown 65532:65532 /var/lib/mongo-adapter
USER 65532:65532
WORKDIR /var/lib/mongo-adapter
EXPOSE 27017
ENTRYPOINT ["mongo-adapter"]
