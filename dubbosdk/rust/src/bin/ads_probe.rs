// Licensed to the Apache Software Foundation (ASF) under one or more
// contributor license agreements.  See the NOTICE file distributed with
// this work for additional information regarding copyright ownership.
// The ASF licenses this file to You under the Apache License, Version 2.0
// (the "License"); you may not use this file except in compliance with
// the License.  You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

use std::env;
use std::process;
use std::time::Duration;

use dubbo_sdk_agent::dubbo_adapter::{DubboRustInvokerBridge, DubboRustRegistryDirectory};
use dubbo_sdk_agent::DubboSdkAgent;

fn main() {
    let args: Vec<String> = env::args().collect();
    if args.len() < 4 {
        eprintln!("usage: ads_probe <xds_addr> <listener_domain> <path> [--rpc <payload>]");
        process::exit(2);
    }
    let addr = &args[1];
    let domain = &args[2];
    let path = &args[3];

    let agent = DubboSdkAgent::start_fail_open_with(|k| match k {
        "XDS_ADDRESS" => Some(addr.clone()),
        "POD_NAMESPACE" => Some("shop".to_string()),
        other => env::var(other).ok(),
    })
    .expect("start_fail_open_with");

    agent.xds_client.set_listener_names(vec![domain.clone()]);
    if !agent.xds_client.sync_once() {
        eprintln!("sync_once failed");
        process::exit(1);
    }

    if args.len() >= 6 && args[4] == "--rpc" {
        let dir = DubboRustRegistryDirectory::new(&agent);
        let urls = dir.service_urls(domain, "org.apache.dubbo.OrderService");
        if urls.is_empty() {
            eprintln!("directory returned no service urls");
            process::exit(1);
        }
        let bridge = DubboRustInvokerBridge::new(&agent);
        let uri = format!("https://{domain}{path}");
        match bridge.invoke_unary(&uri, "application/grpc+json", args[5].as_bytes(), Duration::from_secs(5)) {
            Ok(reply) => {
                println!("{}", String::from_utf8_lossy(&reply));
                return;
            }
            Err(e) => {
                eprintln!("invoke_unary failed: {e}");
                process::exit(1);
            }
        }
    }

    match agent.resolve_endpoint(domain, path) {
        Some(ep) => println!("{}", ep.address()),
        None => {
            eprintln!("no endpoint resolved");
            process::exit(1);
        }
    }
}
