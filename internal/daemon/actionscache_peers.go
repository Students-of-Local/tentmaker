package daemon

import "github.com/Students-of-Local/tentmaker/internal/actionscache"

type podnetUplinker interface {
	PodnetUplinkCgroup() string
}

func procPeers(u uplinker) actionscache.ProcPeers {
	p := actionscache.ProcPeers{Proc: u.ProcDir(), Cgroup: u.UplinkCgroup}
	if pu, ok := u.(podnetUplinker); ok {
		p.PodnetCgroup = pu.PodnetUplinkCgroup
	}
	return p
}
