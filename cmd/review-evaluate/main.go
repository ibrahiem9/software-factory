// review-evaluate inspects local evidence. It never calls providers or merges.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/ibrahiem9/software-factory-public/internal/reviewpolicy"
)

func readJSON(path string, dest any) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return reviewpolicy.DecodeJSON(f, dest)
}

func run(args []string, stdout, stderr io.Writer, now func() time.Time) int {
	flags := flag.NewFlagSet("review-evaluate", flag.ContinueOnError)
	flags.SetOutput(stderr)
	policyPath := flags.String("policy", "", "operator policy JSON file (max_evidence_age_ns is nanoseconds)")
	packetPath := flags.String("packet", "", "local evidence packet JSON file")
	digestOnly := flags.Bool("policy-digest", false, "print the validated policy digest without evaluating a packet")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if *policyPath == "" || (*packetPath == "" && !*digestOnly) || (*packetPath != "" && *digestOnly) || flags.NArg() != 0 {
		fmt.Fprintln(stderr, "usage: review-evaluate -policy policy.json (-packet packet.json | -policy-digest)")
		return 2
	}
	var policy reviewpolicy.Policy
	var packet reviewpolicy.Packet
	if err := readJSON(*policyPath, &policy); err != nil {
		fmt.Fprintf(stderr, "policy: %v\n", err)
		return 2
	}
	if *digestOnly {
		digest, err := reviewpolicy.PolicyDigest(policy)
		if err != nil {
			fmt.Fprintf(stderr, "policy: %v\n", err)
			return 2
		}
		if _, err := fmt.Fprintln(stdout, digest); err != nil {
			fmt.Fprintf(stderr, "result: %v\n", err)
			return 2
		}
		return 0
	}
	if err := readJSON(*packetPath, &packet); err != nil {
		fmt.Fprintf(stderr, "packet: %v\n", err)
		return 2
	}
	result := reviewpolicy.Evaluate(policy, packet, now().UTC())
	if err := json.NewEncoder(stdout).Encode(result); err != nil {
		fmt.Fprintf(stderr, "result: %v\n", err)
		return 2
	}
	if result.Decision != "evidence_passed" {
		return 1
	}
	return 0
}

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr, time.Now)) }
