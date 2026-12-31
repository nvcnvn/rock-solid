package disklog_test
import ("testing";"os";"strconv";"strings";"sync";"github.com/nvcnvn/rock-solid/internal/disklog")
func TestZZPlant(t *testing.T){
 a,_:=strconv.ParseUint(os.Getenv("ZZA"),10,64); n,_:=strconv.ParseUint(os.Getenv("ZZN"),10,64)
 var mu sync.Mutex; var tot resumeSeen
 for w:=uint64(0);w<3;w++{ t.Run("w",func(t *testing.T){t.Parallel()
  var seen resumeSeen
  for s:=a+w;s<a+n;s+=3 { if err:=runResume(t,s,true,disklog.TrustsBehind,disklog.Plants{},&seen);err!=nil{ e:=err.Error(); if os.Getenv("ZZV")==""{e,_,_=strings.Cut(e,"\n")}; t.Logf("ZZ %d %s",s,e)} }
  mu.Lock(); defer mu.Unlock()
  tot.aside+=seen.aside;tot.refused+=seen.refused;tot.healed+=seen.healed;tot.dropped+=seen.dropped;tot.lost+=seen.lost;tot.unsaid+=seen.unsaid;tot.outranked+=seen.outranked;tot.stopped+=seen.stopped
  t.Logf("TOT %+v",tot)
 })}
}
