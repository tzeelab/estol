#!/bin/sh
# Runs on the host while the golden image of the Kafka service is built: KAFKA_BROKERS is the address of the build's broker.
# The topic and its records end up in the image, so every lease starts with them. The client is a throwaway container of the
# same image on the docker host's network (nothing is installed on the host).
set -e
K="docker run --rm --pull never --network host apache/kafka:3.9.0 /opt/kafka/bin"
$K/kafka-topics.sh --bootstrap-server "$KAFKA_BROKERS" --create --topic events --partitions 1 > /dev/null
$K/kafka-producer-perf-test.sh --topic events --num-records 1000 --record-size 100 --throughput -1 \
  --producer-props bootstrap.servers="$KAFKA_BROKERS" > /dev/null
