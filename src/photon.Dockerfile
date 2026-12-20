# syntax=docker/dockerfile:1
# fareline-photon: Photon with the address index of Texas baked in, for the
# environments no shared volume reaches (staging's hosts). The build context
# is data/photon after make photon.
FROM eclipse-temurin:21-jre
ARG PHOTON=1.3.0
COPY photon-${PHOTON}.jar /photon/photon.jar
COPY photon_data /photon/photon_data
# The import's locks: a lock in an image layer copied up on its first write
# looks to OpenSearch changed by an outside force.
RUN find /photon/photon_data -name '*.lock' -delete
WORKDIR /photon
EXPOSE 2322
CMD ["java", "-Xmx1g", "-jar", "/photon/photon.jar", "serve", "-data-dir", "/photon", "-listen-ip", "0.0.0.0"]
