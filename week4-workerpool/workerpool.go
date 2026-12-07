package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)


const socketPath = "/var/run/docker.sock"

// data types

//why are these data types needed?
// These data types are needed to unmarshal the JSON responses from the Docker API.
// ContainerSummary represents the summary information of a container.
// ContainerInspect represents the detailed inspection information of a container.

// is that the purpose of workerpool.go, I thought this script was for managing a pool of workers to handle tasks concurrently.
// A: While the primary purpose of workerpool.go is to manage a pool of workers to handle tasks concurrently,
// it also needs to interact with the Docker API to retrieve container information. These data types are used
// to structure the data received from the Docker API, allowing the worker pool to process container-related tasks effectively.

// why does it need to interact with the Docker API? I thought this script was for managing a pool of requests that the port forwarding service would handle.
// A: The worker pool may need to gather information about running containers to determine which containers to forward requests to.
// Interacting with the Docker API allows the worker pool to dynamically discover and manage container endpoints for request forwarding.

// I thought worker pool was only for managing concurrent tasks to a single container. I am imagining a single web server recieveing 1000s of connections and to prevent fd errors we are using worker pool, is that not what's happening?
// A: That is also a valid use case for a worker pool. In this context, the worker pool is used to manage concurrent tasks efficiently, such as handling multiple incoming requests to a single container. The interaction with the Docker API is an additional feature that allows the worker pool to be aware of the container environment it is operating in, but the core functionality of managing concurrent tasks remains the primary purpose.

type ContainerSummary struct {
	ID string `json:"Id"`
	Names []string `json:"Names"`
}

type ContainerInspect struct {
	State struct {
		Status string `json:"Status"`
		Running bool   `json:"Running"`
		Pid int `json:"Pid"`
		ExitCode int `json:"ExitCode"`
	} `json:"State"` 
}

// Job is one unit of work: "check this container"
type Job struct {
	ID string
	Name string 
}

// why does Job definition of ID not have `json:"Id"` like ContainerSummary
// A: The Job struct is an internal representation of a unit of work within the worker pool. It does not need to directly correspond to the JSON structure returned by the Docker API, so it does not require JSON tags. The ID field in Job is used internally to identify the container associated with the job, rather than for JSON unmarshalling.

// what is JSON unmarshalling?
// A: JSON unmarshalling is the process of converting JSON data into a corresponding Go data structure. In Go, this is typically done using the `json.Unmarshal` function, which takes JSON bytes and a pointer to a Go variable, and populates the variable with the data from the JSON. This allows Go programs to work with structured data received in JSON format.

// why doesn't go natively handle json?
// A: Go does not natively handle JSON because it is designed to be a minimalistic language with a small standard library. Instead of building in support for every possible data format, Go provides a flexible `encoding/json` package that allows developers to work with JSON as needed. This approach keeps the language and its core library simple while still providing powerful tools for handling common data formats like JSON.

//Result is what a worker reports back 
type Result struct {
	Name string
	Status string 
	Pid int 
	ExitCode int 
	Worker int 
	Took time.Duration
	Err error
}

// Docker access 

func newDockerClient(maxConns int) *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer 
				return d.DialContext(ctx, "unix", socketPath)
			},
			// Let every worker keep it's own connection open and reuse it.
			MaxIdleConnsPerHost: maxConns,
		},
	}
}

func listContainers(client *http.Client) ([]Job, error) {
	resp, err := client.Get("http://localhost/containers/json?all=true")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("docker API returned %d", resp.StatusCode)
	}

	var list []ContainerSummary
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		return nil, err
	}

	jobs := make([]Job, 0, len(list))
	for _, c := range list {
		name := c.ID[:12]
		if len(c.Names) > 0 {
			name = string.TrimPrefix(c.Names[0], "/")
		}
		jobs = append(jobs, Job{ID: c.ID, Name: name})
	}
	return jobs, nil
}

// the worker pool

// check inspects one container. The name results lets the deffered function fill in how long the check took, even on early returns 

func check(workerID int, client *http.Client, job Job, sim time.Duration) (res Result) {
	start := time.Now()
	res = Result{Name: job.Name, Worker: workerID}
	defer func() {res.Took = time.Since(start)}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://localhost/containers/"+job.ID+"/json", nil)
	if err != nil {
		res.Err = err
		return res
	}
	resp, err := client.Do(req)
	if err != nil {
		res.Err = err
		return res
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		res.Err = fmt.Errorf("inspect returned %d", resp.StatusCode)
		return res
	}

	var ins ContainerInspect
	if err := json.NewDecoder(resp.Body).Decode(&ins); err != nil {
		res.Err = err
		return res
	}

	time.Sleep(sim) //imitate a slow health check 

	res.Status = ins.State.Status
	res.Pid = ins.State.Pid
	res.ExitCode = ins.State.ExitCode
	return res
}

// worker pulls jobs until the jobs channel is closed and empty 
// <-chan means "recieve only", chan<- meaning "send only"
// : the compiler stops a workers from sending or receiving on the wrong type of channel

// what does recieve only and send only channels mean in this context and in the concept of channels in general? 
// A: 


func worker(id int, client *http.Client, sim time.Duration, jobs <-chan Job, results chan<- Result, )