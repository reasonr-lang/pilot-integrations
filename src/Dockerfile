# syntax=docker/dockerfile:1
# The fareline-integrations image: the service built from its module
# (src/integrations). The build context is the repository's root (see
# .dockerignore); make images runs:
#
#   docker build -f src/Dockerfile -t fareline-integrations:0.7.11 .
FROM golang:1.27.4 AS build
WORKDIR /src/integrations
COPY src/integrations/go.mod src/integrations/go.sum ./
RUN go mod download
COPY src/integrations/ ./
RUN CGO_ENABLED=0 go build -o /fareline-integrations .

FROM gcr.io/distroless/static-debian13
COPY --from=build /fareline-integrations /fareline-integrations
EXPOSE 8090
ENTRYPOINT ["/fareline-integrations"]
