# syntax=docker/dockerfile:1
# fareline-osrm: OSRM with the routing graph of the Austin metro area baked
# in, for the environments no shared volume reaches (staging's hosts). The
# build context is data/ after make map.
FROM ghcr.io/project-osrm/osrm-backend:v5.27.1
COPY austin.osrm* /data/
EXPOSE 5000
CMD ["osrm-routed", "--algorithm", "mld", "/data/austin.osrm"]
