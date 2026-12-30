(ns rock-solid
  "Jepsen's test of a rock-solid cluster. Five nodes, each a storage node with a mount of one volume; the first three are the
  control plane's voters too. Clients run transactions on lists kept in files, under flock (txn.py). Jepsen kills and pauses
  daemons and cuts the network, and its checker, Elle, looks for any result that no one-at-a-time order of the transactions
  explains: a lost append, a stale read, two holders of one lock."
  (:require [clj-commons.slingshot :refer [try+]]
            [clojure.data.json :as json]
            [clojure.string :as str]
            [jepsen [checker :as checker]
                    [cli :as cli]
                    [client :as client]
                    [control :as c]
                    [core :as jepsen]
                    [db :as db]
                    [generator :as gen]
                    [lazyfs :as lazyfs]
                    [tests :as tests]
                    [util :as util]]
            [jepsen.control.net :as cnet]
            [jepsen.control.util :as cu]
            [jepsen.nemesis.combined :as nc]
            [jepsen.tests.cycle.append :as append]))

(def bin "/usr/local/bin/rock-solid")
(def dir "/var/lib/rs")
(def mount "/mnt/rs")
(def disks "The directory of a node's two disk files. With --power-cuts it is a LazyFS." (lazyfs/lazyfs (str dir "/disks")))

(defn number [test node] (inc (.indexOf ^java.util.List (:nodes test) node)))
(defn voter? [test node] (<= (number test node) 3))

(defn addresses
  "id=ip:port of these nodes, comma-separated, a node's id being base plus its number."
  [test nodes base port]
  (str/join "," (for [n nodes] (str (+ base (number test n)) "=" (cnet/ip n) ":" port))))

(defn ctl [test] (addresses test (take 3 (:nodes test)) 0 7000))
(defn peers [test] (addresses test (:nodes test) 10 7110))

(defn daemon! [log & args]
  (apply cu/start-daemon! {:chdir dir, :logfile (str dir "/" log ".log"), :pidfile (str dir "/" log ".pid")
                           :match-executable? false}
         bin args))

(defn start-storage! [test node]
  (let [n (number test node), ip (cnet/ip node)]
    (when (voter? test node)
      (daemon! "ctl" :ctl :-node n :-voters (ctl test) :-disk "disks/ctl" :-format :-admin (str ip ":9401")))
    (daemon! "node" :node :-node (+ 10 n) :-ctl (ctl test) :-peers (peers test) :-listen (str ip ":7110")
             :-device "disks/data" :-admin (str ip ":9411"))))

(defn start-mount! [test node]
  (let [n (number test node), ip (cnet/ip node)]
    (when-not (cu/daemon-running? (str dir "/client.pid"))
      (c/exec :umount :-l mount (c/lit "2>/dev/null || true"))) ; a killed daemon leaves its mount behind
    (daemon! "client" :node :-role "client" :-node (+ 20 n) :-ctl (ctl test) :-peers (peers test)
             :-listen (str ip ":7210") :-admin (str ip ":9421") :-mount (str "1:" mount))))

(defn signal! [s] (c/exec :pkill (str "-" s) :-x "rock-solid" (c/lit "|| true")))

(defn cluster [power-cuts]
  (reify
    db/DB
    (setup! [_ test node]
      ; LazyFS would hold a file it is asked to lengthen in memory, all 8 GB, so its disk file is made underneath it.
      (let [under (if power-cuts (:data-dir disks) (:dir disks))]
        (c/exec :mkdir :-p under mount)
        (c/exec :truncate :-s "8G" (str under "/data")))
      (when power-cuts (lazyfs/mount! disks))
      (start-storage! test node)
      (jepsen/synchronize test 120)
      (when (= 1 (number test node))
        (util/await-fn #(c/exec bin :pool 1 :-ctl (ctl test) :-preset "rep3") {:timeout 120000})
        (c/exec bin :volume :create :-pool 1 :-size 1099511627776 :-ctl (ctl test) :-peers (peers test) :-timeout "60s"))
      (jepsen/synchronize test 240)
      (start-mount! test node)
      (util/await-fn #(c/exec :mountpoint :-q mount) {:timeout 120000})
      (c/exec :mkdir :-p (str mount "/lists")))
    (teardown! [_ _ _]
      (signal! "KILL")
      (c/exec :umount :-l mount (c/lit "2>/dev/null || true"))
      (when power-cuts (lazyfs/umount! disks)))

    db/Kill
    (kill! [_ _ _]
      (signal! "KILL")
      (when power-cuts (lazyfs/lose-unfsynced-writes! disks)))
    (start! [_ test node] (start-storage! test node) (start-mount! test node))

    db/Pause
    (pause! [_ _ _] (signal! "STOP"))
    (resume! [_ _ _] (signal! "CONT"))

    db/LogFiles
    (log-files [_ test node]
      (for [log (if (voter? test node) ["ctl" "node" "client"] ["node" "client"])] (str dir "/" log ".log")))))

(defrecord Client [no-locks node]
  client/Client
  (open! [this _ node] (assoc this :node node))
  (setup! [_ _])
  (invoke! [_ test op]
    (try+
      (let [out (c/with-session node (get-in test [:sessions node])
                  (c/exec :timeout :-s "KILL" 15 :python3 "/txn.py" (json/write-str (:value op)) (when no-locks :--no-locks)))]
        (assoc op :type :ok, :value (mapv (fn [[f k v]] [(keyword f) k v]) (json/read-str out))))
      (catch [:type :jepsen.control/nonzero-exit] {:keys [exit err]}
        (assoc op :type (if (= 3 exit) :fail :info), :error [exit (str/trim (str err))]))))
  (teardown! [_ _])
  (close! [_ _]))

(defn one-append
  "A crash halfway through two appends could leave one of them, and files promise no more; so each append after a
  transaction's first becomes a read."
  [op]
  (update op :value (fn [ops]
                      (let [[before [a & after]] (split-with #(not= :append (first %)) ops)]
                        (vec (concat before (when a [a]) (for [[_ k] after] [:r k nil])))))))

(defn work-under-faults
  "A cluster that answers nothing also never answers wrongly; so transactions must succeed between the first fault and the
  last: one a second or more."
  []
  (reify checker/Checker
    (check [_ test history _]
      (let [end   (* 1000000000 (:time-limit test))
            start (or (:time (first (filter #(= :nemesis (:process %)) history))) end)
            n     (count (filter #(and (= :ok (:type %)) (< start (:time %) end)) history))]
        {:valid? (<= (/ (- end start) 1000000000) n), :ok-count n}))))

(defn rock-solid-test [opts]
  (let [db       (cluster (:power-cuts opts))
        workload (append/test {:key-count 8, :min-txn-length 1, :max-txn-length 4, :max-writes-per-key 64
                               :consistency-models [:strict-serializable]})
        nemesis  (let [faults {:db db, :interval (:interval opts), :faults #{:kill :pause :partition}}]
                   (nc/compose-packages [(nc/partition-package faults) (nc/db-package faults)]))]
    (merge tests/noop-test
           opts
           {:name      (str "rock-solid" (when (:power-cuts opts) " power cuts") (when (:no-locks opts) " no locks"))
            :db        db
            :client    (Client. (:no-locks opts) nil)
            :nemesis   (:nemesis nemesis)
            :checker   (checker/compose {:elle       (:checker workload)
                                         :work-under-faults (work-under-faults)
                                         :stats      (checker/stats)
                                         :exceptions (checker/unhandled-exceptions)
                                         :perf       (checker/perf {:nemeses (:perf nemesis)})})
            :generator ((:wrap-generator workload)
                        (gen/phases
                          (->> (:generator workload)
                               (gen/map one-append)
                               (gen/stagger (/ (:rate opts)))
                               (gen/nemesis (gen/phases (gen/sleep 10) (:generator nemesis)))
                               (gen/time-limit (:time-limit opts)))
                          (gen/log "Healing; then every list is read once more")
                          (gen/nemesis (:final-generator nemesis))
                          (gen/sleep 40)
                          (gen/clients (:final-generator workload))))})))

(def options
  [[nil "--power-cuts" "A killed node also loses what its disks were not asked to sync, as when its power goes."]
   [nil "--interval SECONDS" "Between one fault and the next, on average." :default 45, :parse-fn parse-long, :validate [pos? "must be positive"]]
   [nil "--rate HZ" "Transactions a second." :default 40, :parse-fn parse-long, :validate [pos? "must be positive"]]
   [nil "--no-locks" "Take no locks: the test must then fail."]])

(defn -main [& args]
  (cli/run! (cli/single-test-cmd {:test-fn rock-solid-test, :opt-spec options}) args))
