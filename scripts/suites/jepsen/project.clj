(defproject rock-solid-jepsen "0.1.0"
  :description "Jepsen's test of a rock-solid cluster: ../jepsen.sh runs it."
  :dependencies [[org.clojure/clojure "1.12.0"]
                 [jepsen "0.3.17"]
                 [org.clojure/data.json "2.5.1"]]
  :jvm-opts ["-Xmx6g" "-Djava.awt.headless=true"]
  :main rock-solid)
