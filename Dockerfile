FROM golang:alpine AS build
RUN apk add --no-cache build-base git
WORKDIR /src
COPY . .
RUN go mod download
RUN go build -o /soulshack ./cmd/soulshack

FROM alpine
RUN apk add --no-cache ca-certificates bubblewrap
COPY --from=build /src/examples /examples
COPY --from=build /soulshack /soulshack

ENTRYPOINT ["/soulshack"]
