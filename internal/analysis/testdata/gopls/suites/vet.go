package m

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
)

type guarded struct{ mu sync.Mutex }

func copied(g guarded) {}

func Vet(b bool, s []int, p *int) {
	fmt.Printf("%d", "x")
	ctx, _ := context.WithCancel(context.Background())
	_ = ctx
	s = append(s)
	s = s
	fmt.Println(s)
	var target error
	errors.As(target, target)
	strings.ToUpper("x")
	if b && b {
		log.Printf("%s")
	}
	if p == nil {
		println(*p)
	}
	var wg sync.WaitGroup
	go func() {
		wg.Add(1)
		defer wg.Done()
	}()
	wg.Wait()
	copied(guarded{})
	return
	println()
}
